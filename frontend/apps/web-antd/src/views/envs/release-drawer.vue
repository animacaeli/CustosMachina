<script lang="ts" setup>
import type { ReleaseItem } from '#/api/release';

import {
  computed,
  onBeforeUnmount,
  onMounted,
  ref,
  shallowRef,
  watch,
} from 'vue';

import { LoadingOutlined } from '@ant-design/icons-vue';
import { message } from 'ant-design-vue';

import {
  createReleaseApi,
  getActiveColorApi,
  getReleaseApi,
  getReleasesApi,
  promoteReleaseApi,
} from '#/api/release';
import AiAssist from '#/components/ai-assist.vue';

import { useReleaseTarget } from './use-release-target';

defineOptions({ name: 'ReleaseDrawer' });

const props = defineProps<{
  env: 'canary' | 'prod' | 'test';
  projectId: number;
  projectName: string;
}>();

const emit = defineEmits<{ changed: []; close: [] }>();
const {
  checkTarget,
  checking,
  passedTags,
  problem,
  selectedTag,
  target,
  targetLabel,
} = useReleaseTarget(props.projectId, props.env);
let disposed = false;

// P8-M2：发布前检查的场景上下文（借 content 字段带结构化信息，模型按提示词用工具自查）
const releaseCheckContext = computed(() => ({
  content: `即将发布 —— 项目ID: ${props.projectId ?? '-'}，环境: ${props.env}，标签: ${selectedTag.value || '-'}${
    activeColor.value ? `，当前蓝绿活跃色: ${activeColor.value}` : ''
  }`,
  fileName: 'release-check',
  fileType: 'ctx',
}));

const list = ref<ReleaseItem[]>([]);

// 蓝绿：正式环境当前活跃色（空 = 尚未启用蓝绿/首次发布）
const activeColor = ref('');
const promotedContainer = ref(''); // 转正后的稳态容器名（空=可转正）
const promoting = ref(false);
const drainSecs = ref(30); // 蓝绿 drain 窗口（秒）

// 发布进行中的记录：行内部署按钮转圈、发布按钮互斥；列表 3s 轮询至终态
const anyRunning = computed(() =>
  list.value.some((r) => r.status === 'running'),
);
let listPoll: ReturnType<typeof setInterval> | undefined;
watch(anyRunning, async (running, previous) => {
  if (running && !listPoll) {
    listPoll = setInterval(() => {
      load().catch((error) => console.warn('[load]', error));
    }, 3000);
  } else if (!running) {
    if (listPoll) clearInterval(listPoll);
    listPoll = undefined;
    if (previous && !disposed) {
      await checkTarget();
      if (disposed) return;
      emit('changed');
      await loadActiveColor();
    }
  }
});
onBeforeUnmount(() => {
  disposed = true;
  if (listPoll) clearInterval(listPoll);
  stopReleasePoll();
});
async function loadActiveColor() {
  if (props.env !== 'prod' || target.value?.runtime !== 'compose') {
    activeColor.value = '';
    return;
  }
  try {
    const res = await getActiveColorApi(props.projectId);
    activeColor.value = res.color ?? '';
    promotedContainer.value = res.promoted ?? '';
  } catch {
    activeColor.value = '';
    promotedContainer.value = '';
  }
}

// 转正：活跃色容器 rename 为稳态 <proj>-prod-1 + conf 恒定名（命名统一批 3）
async function doPromote() {
  if (!props.projectId) return;
  promoting.value = true;
  try {
    await promoteReleaseApi(props.projectId);
    message.success('已转正：容器名与 nginx conf 已切换为稳态名');
  } catch {
    // 拦截器已提示
  } finally {
    if (!disposed) {
      await refresh();
      emit('changed');
    }
    promoting.value = false;
  }
}

// test 环境的 tag 形如 "分支@dev1"——拆成 标签/槽位 两列
function splitTag(tag: string): { branch: string; slot: string } {
  const at = tag.lastIndexOf('@');
  if (at === -1) return { branch: tag, slot: '-' };
  return { branch: tag.slice(0, at), slot: tag.slice(at + 1) };
}

const columns = computed(() => {
  const base = [
    { title: '发布人', dataIndex: 'releaseBy', width: 100 },
    { title: '时间', key: 'time', width: 170 },
    { title: '耗时', key: 'duration', width: 80 },
    { title: '状态', key: 'status', width: 90 },
    { title: '操作', key: 'action', width: 120 },
  ];
  if (props.env === 'test') {
    return [
      { title: '标签', key: 'tagcol' },
      { title: '槽位', key: 'slot', width: 80 },
      ...base,
    ];
  }
  return [{ title: '标签', dataIndex: 'tag' }, ...base];
});
// 正式环境发布历史加"颜色"列（蓝绿落点）
const columnsWithColor = computed(() =>
  props.env === 'prod'
    ? [
        { title: '标签', dataIndex: 'tag' },
        { title: '颜色', key: 'color', width: 80 },
        ...columns.value.slice(1),
      ]
    : columns.value,
);
const total = ref(0);
const page = ref(1);
const size = ref(10);
const loading = ref(false);

const pending = shallowRef<{ tag: string; repeat: boolean }>();
const listFailed = shallowRef(false);
const releasing = ref(false);
const deployingTag = ref<null | string>(null); // 行级 loading：只转圈当前部署的标签

const canPublish = computed(
  () =>
    !!target.value &&
    !checking.value &&
    !releasing.value &&
    !anyRunning.value &&
    !promoting.value &&
    !loading.value &&
    !listFailed.value,
);
const canSubmit = computed(
  () =>
    canPublish.value &&
    !!selectedTag.value &&
    passedTags.value.includes(selectedTag.value),
);

function fmtDuration(secs: number) {
  if (secs > 0) {
    return secs >= 60 ? `${Math.floor(secs / 60)}m${secs % 60}s` : `${secs}s`;
  }
  return '-'; // 0=未记录（历史槽位记录漏记耗时），不为亚秒部署误导显示 <1s
}

// ---- 部署日志（CD 输出）----
const logOpen = ref(false);
const logText = ref('');
const logTitle = ref('');
// 发布进行中的记录：日志弹窗每 3s 轮询单条（阶段日志增量刷库）
let releasePollTimer: ReturnType<typeof setInterval> | undefined;
function stopReleasePoll() {
  if (releasePollTimer) {
    clearInterval(releasePollTimer);
    releasePollTimer = undefined;
  }
}

function openLog(record: ReleaseItem) {
  logTitle.value = `${record.tag} 部署日志`;
  logText.value = record.output || '（无输出）';
  logOpen.value = true;
  stopReleasePoll();
  if (record.status === 'running') {
    releasePollTimer = setInterval(async () => {
      try {
        const r = await getReleaseApi(record.id);
        if (disposed || !logOpen.value) return;
        logText.value = r.output || '（无输出）';
        const stMap: Record<string, string> = {
          failed: '失败',
          running: '进行中',
          success: '成功',
        };
        const stLabel = stMap[r.status] ?? r.status;
        logTitle.value = `${r.tag} 部署日志（${stLabel}）`;
        if (r.status !== 'running') {
          stopReleasePoll();
          page.value = 1;
          await load().catch((error) => console.warn('[load]', error));
          await loadActiveColor();
        }
      } catch {
        stopReleasePoll();
      }
    }, 3000);
  }
}

const envTitles: Record<string, string> = {
  canary: '灰度环境发布',
  prod: '正式环境发布',
  test: '测试环境发布',
};

let listRequest = 0;
async function load() {
  if (disposed) return;
  const request = ++listRequest;
  loading.value = true;
  try {
    const res = await getReleasesApi({
      env: props.env,
      page: page.value,
      projectId: props.projectId,
      size: size.value,
    });
    if (disposed || request !== listRequest) return;
    listFailed.value = false;
    list.value = res.items ?? [];
    total.value = res.total ?? 0;
  } catch {
    if (request === listRequest) listFailed.value = true;
  } finally {
    if (request === listRequest) loading.value = false;
  }
}

async function refresh() {
  await Promise.all([load(), checkTarget()]);
  if (!disposed) await loadActiveColor();
}
onMounted(refresh);
watch(page, load);

function confirmRelease(record?: ReleaseItem) {
  if (!canPublish.value) return;
  if (record) {
    if (
      record.projectId !== props.projectId ||
      record.envType !== props.env ||
      record.status === 'running'
    )
      return;
    pending.value = { tag: record.tag, repeat: true };
  } else if (canSubmit.value && selectedTag.value) {
    pending.value = { tag: selectedTag.value, repeat: false };
  }
}

async function executeRelease() {
  const request = pending.value;
  const binding = target.value;
  if (!canPublish.value || !binding || !request || disposed) return;
  if (
    !request.repeat &&
    (!canSubmit.value || selectedTag.value !== request.tag)
  )
    return;
  pending.value = undefined;
  releasing.value = true;
  deployingTag.value = request.repeat ? request.tag : null;
  try {
    const rel = await createReleaseApi({
      drainSecs: drainSecs.value || undefined,
      envType: props.env,
      projectId: props.projectId,
      expectedTarget: {
        runtime: binding.runtime,
        serverId: binding.serverId,
        clusterId: binding.clusterId ?? 0,
      },
      tag: request.tag,
    });
    if (disposed) return;
    selectedTag.value = undefined;
    page.value = 1;
    await (rel.status === 'running' ? load() : refresh());
    if (disposed) return;
    emit('changed');
    if (rel.status === 'running') {
      message.info(`发布 #${rel.id} 已受理，可在部署日志中查看进度`);
      openLog(rel);
    } else if (rel.status === 'success') {
      message.success(`已发布 ${rel.tag}`);
    } else {
      message.error(`发布失败：${(rel.output ?? '').slice(0, 200)}`);
    }
  } catch {
    // 请求可能已到达服务端，重新核对目标和发布记录。
    if (!disposed) await refresh();
  } finally {
    releasing.value = false;
    deployingTag.value = null;
  }
}

function fmtTime(v: string) {
  return v ? new Date(v).toLocaleString('zh-CN', { hour12: false }) : '-';
}
</script>

<template>
  <a-drawer
    open
    :title="`${envTitles[env]} · ${projectName} (#${projectId})`"
    :width="860"
    @close="emit('close')"
  >
    <a-alert
      v-if="problem || listFailed"
      class="mb-3"
      show-icon
      type="warning"
      :message="problem || '发布历史读取失败，暂时无法确认进行中的发布。'"
    >
      <template #action>
        <a-button size="small" :loading="checking || loading" @click="refresh">
          重新检查
        </a-button>
      </template>
    </a-alert>
    <div v-else-if="targetLabel" class="text-muted-foreground mb-3 text-sm">
      部署目标 · {{ targetLabel }}
      <span v-if="!passedTags.length">
        没有通过 CI 的标签，请在构建记录中检查运行结果。</span
      >
    </div>
    <div class="mb-4 flex flex-wrap items-center gap-2">
      <a-select
        v-model:value="selectedTag"
        :loading="checking"
        :disabled="checking || !passedTags.length || releasing"
        :options="passedTags.map((t) => ({ label: t, value: t }))"
        :placeholder="
          passedTags.length === 0
            ? '暂无已通过 CI 的标签'
            : '选择已通过 CI 的标签'
        "
        show-search
        style="width: 320px"
      />
      <a-button
        :disabled="!canSubmit"
        :loading="releasing || anyRunning"
        danger
        type="primary"
        @click="confirmRelease()"
      >
        {{ anyRunning ? '发布中…' : '发布' }}
      </a-button>
      <a-button
        v-if="props.env === 'prod' && activeColor && !promotedContainer"
        :disabled="!canPublish"
        :loading="promoting"
        title="确认新版本稳定后点击：容器改名与 conf 切换为项目稳态名"
        @click="doPromote"
      >
        转 正
      </a-button>
      <!-- P8-M2 发布前检查（advisory）：AI 综合构建/配置/回滚基线给 GO/NO-GO
           建议——仅供参考，绝不构成发布闸门（AI 安全红线） -->
      <AiAssist
        apply-label="查 看 结 论"
        :context="releaseCheckContext"
        :extract="(r: string) => r"
        scene="release_check"
        title="AI 发布前检查"
      >
        <template #default="{ open: openCheck }">
          <a-button
            :disabled="!selectedTag"
            size="small"
            title="AI 发布前检查（建议仅供参考）"
            @click="openCheck"
          >
            ✨ 检查
          </a-button>
        </template>
      </AiAssist>
      <a-tag
        v-if="env === 'prod' && target?.runtime === 'compose' && activeColor"
        :color="activeColor === 'blue' ? 'blue' : 'green'"
      >
        活跃色：{{ activeColor }}
      </a-tag>
      <a-tooltip
        v-if="env === 'prod' && target?.runtime === 'compose'"
        title="蓝绿 drain 窗口（秒）：存量连接在旧颜色上跑完的等待时间"
      >
        <a-input-number
          v-model:value="drainSecs"
          :min="5"
          :max="600"
          size="small"
          style="width: 90px"
        />
      </a-tooltip>
    </div>
    <a-table
      :columns="columnsWithColor"
      :data-source="list"
      :loading="loading"
      :pagination="{
        current: page,
        pageSize: size,
        total,
        showSizeChanger: false,
        onChange: (p: number) => (page = p),
      }"
      row-key="id"
      size="middle"
    >
      <template #bodyCell="{ column, record }">
        <template v-if="column.key === 'tagcol'">
          {{ splitTag(record.tag).branch }}
        </template>
        <template v-else-if="column.key === 'slot'">
          {{ splitTag(record.tag).slot }}
        </template>
        <template v-else-if="column.key === 'time'">
          {{ fmtTime(record.createdAt) }}
        </template>
        <template v-else-if="column.key === 'duration'">
          {{ fmtDuration(record.durationSecs) }}
        </template>
        <template v-else-if="column.key === 'color'">
          <a-tag
            v-if="record.color"
            :color="record.color === 'blue' ? 'blue' : 'green'"
          >
            {{ record.color === 'blue' ? '蓝' : '绿' }}
          </a-tag>
          <span v-else>—</span>
        </template>
        <template v-else-if="column.key === 'status'">
          <LoadingOutlined
            v-if="record.status === 'running'"
            class="mr-1"
            spin
          />
          <a-tag v-else :color="record.status === 'success' ? 'green' : 'red'">
            {{
              record.status === 'success'
                ? '成功'
                : record.status === 'running'
                  ? '进行中'
                  : '失败'
            }}
          </a-tag>
        </template>
        <template v-else-if="column.key === 'action'">
          <a-button
            :disabled="!canPublish || record.status === 'running'"
            :loading="
              record.status === 'running' || deployingTag === record.tag
            "
            size="small"
            type="link"
            @click="confirmRelease(record)"
          >
            重发
          </a-button>
          <a-button size="small" type="link" @click="openLog(record)">
            日志
          </a-button>
        </template>
      </template>
    </a-table>

    <a-modal
      :open="!!pending"
      :title="pending?.repeat ? '按历史标签重新发布' : '确认发布'"
      :ok-button-props="{ danger: true, disabled: !canPublish }"
      ok-text="确认发布"
      @cancel="pending = undefined"
      @ok="executeRelease"
    >
      <p>项目 · {{ projectName }} (#{{ projectId }})</p>
      <p>环境 · {{ envTitles[env] }} · {{ targetLabel }}</p>
      <p>标签 · {{ pending?.tag }}</p>
      <p v-if="pending?.repeat">
        将重新读取此标签对应的部署文件，内容可能与历史发布不同。
      </p>
      <p v-if="env !== 'test' && target?.runtime === 'compose'">
        目标主机需配置业务入口探测地址。切流后若无法核对实际容器，将保留新旧容器并暂停后续发布。
      </p>
      <p v-if="env === 'prod'">
        本次操作可能改变线上流量。若切换结果不明，请核对实际入口后再操作。
      </p>
    </a-modal>

    <a-modal
      v-model:open="logOpen"
      :title="logTitle"
      :width="820"
      footer=""
      @cancel="stopReleasePoll"
    >
      <pre
        class="max-h-[65vh] overflow-auto rounded p-3 text-xs leading-5"
        style="color: #c9d1d9; background: #0b0e14"
        >{{ logText }}</pre>
    </a-modal>
  </a-drawer>
</template>
