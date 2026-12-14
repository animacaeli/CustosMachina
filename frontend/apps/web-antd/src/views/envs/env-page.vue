<script lang="ts" setup>
import type { EnvStatus, Project } from '#/api/projects';

import { computed, onBeforeUnmount, onMounted, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import { useAccess } from '@vben/access';

import { message } from 'ant-design-vue';

import { getBuildsApi } from '#/api/ci';
import { deleteProjectApi, getProjectsApi } from '#/api/projects';
import ProjectFollowStar from '#/components/project-follow-star.vue';

import ProjectForm from '../projects/project-form.vue';
import BuildDrawer from './build-drawer.vue';
import PolicyDrawer from './policy-drawer.vue';
import ProjectDetailDrawer from './project-detail-drawer.vue';
import ReleaseDrawer from './release-drawer.vue';
import SlotDrawer from './slot-drawer.vue';

defineOptions({ name: 'EnvPage' });

const props = defineProps<{ env: 'canary' | 'prod' | 'test' }>();

interface EnvMeta {
  actions: Array<'build' | 'policy' | 'release' | 'slot'>;
  desc: string;
  title: string;
}

const envMeta: Record<'canary' | 'prod' | 'test', EnvMeta> = {
  canary: {
    actions: ['build', 'release', 'policy'],
    desc: '打 canary-yyyymmdd-缩写 标签自动构建；发布与流量策略在此操作',
    title: '灰度环境',
  },
  prod: {
    actions: ['build', 'release'],
    desc: '打 v* 标签自动构建，构建通过后手动发布（仅管理员）',
    title: '正式环境',
  },
  test: {
    actions: ['build', 'release', 'slot'],
    desc: '全自动 CI/CD：占用槽位后 push 分支即自动重建测试环境',
    title: '测试环境',
  },
};
const meta = computed(() => envMeta[props.env]);
const actionLabel: Record<string, string> = {
  build: '构建',
  policy: '策略',
  release: '发布',
  slot: '槽位',
};

const loading = ref(false);
const projects = ref<Project[]>([]);
const keyword = ref('');
const route = useRoute();
const router = useRouter();
const projectFilter = computed(() => route.query.project);
function clearProjectFilter() {
  const { project: _project, ...query } = route.query;
  void router.replace({ query });
}

// 当前环境（prod/canary/test）在该项目的运行概览；无记录返回空对象（模板安全取值）
function envStat(record: Project): Partial<EnvStatus> {
  return record.envs?.find((e) => e.envType === props.env) ?? {};
}

const filtered = computed(() => {
  const kw = keyword.value.trim().toLowerCase();
  const ordered = projects.value.toSorted(
    (a, b) => Number(!!b.following) - Number(!!a.following),
  );
  const scoped = projectFilter.value
    ? ordered.filter((p) => String(p.id) === projectFilter.value)
    : ordered;
  if (!kw) return scoped;
  return scoped.filter(
    (p) =>
      p.name.toLowerCase().includes(kw) ||
      p.repoPath.toLowerCase().includes(kw),
  );
});

async function load() {
  loading.value = true;
  try {
    projects.value = await getProjectsApi();
  } finally {
    loading.value = false;
  }
}

onMounted(load);

// ---- 行内抽屉（同一时刻只开一个，作用于当前行项目） ----
const currentId = ref<number | undefined>();
const currentProject = computed(() =>
  projects.value.find((p) => p.id === currentId.value),
);
// 构建进行中的项目（构建按钮转圈）：轮询本环境 builds 的 running/pending
const buildingProjectIds = ref<number[]>([]);
let buildPoll: ReturnType<typeof setInterval> | undefined;

async function pollRunningBuilds() {
  try {
    const res = await getBuildsApi({
      env: props.env,
      page: 1,
      projectId: 0,
      size: 100,
    });
    buildingProjectIds.value = (res.items ?? [])
      .filter((b) => b.status === 'running' || b.status === 'pending')
      .map((b) => b.projectId);
  } catch {
    // 查询失败不影响页面
  }
}

onMounted(() => {
  pollRunningBuilds();
  buildPoll = setInterval(pollRunningBuilds, 5000);
});
onBeforeUnmount(() => {
  if (buildPoll) clearInterval(buildPoll);
});

const openDrawer = ref<'' | 'build' | 'detail' | 'policy' | 'release' | 'slot'>(
  '',
);

function open(
  which: 'build' | 'detail' | 'policy' | 'release' | 'slot',
  p: Project,
) {
  currentId.value = p.id;
  openDrawer.value = which;
}

const { hasAccessByRoles } = useAccess();
const canManage = computed(() => hasAccessByRoles(['admin', 'superadmin']));
const formOpen = ref(false);
const editing = ref<Project>();

function openForm(project?: Project) {
  editing.value = project;
  formOpen.value = true;
}

async function onSaved(createdId?: number) {
  formOpen.value = false;
  if (createdId) {
    if (projectFilter.value) clearProjectFilter();
    keyword.value = '';
    currentId.value = createdId;
    openDrawer.value = 'detail';
  }
  await load();
}

async function onDelete(p: Project) {
  await deleteProjectApi(p.id);
  message.success(`已删除 ${p.name}`);
  await load();
}
</script>

<template>
  <div class="p-4">
    <a-card>
      <template #title>
        <span class="text-base">{{ meta.title }}</span>
        <span class="text-muted-foreground ml-2 text-xs font-normal">{{
          meta.desc
        }}</span>
      </template>
      <template #extra>
        <div class="flex items-center gap-2">
          <a-button
            v-if="projectFilter"
            size="small"
            @click="clearProjectFilter"
          >
            显示全部项目
          </a-button>
          <a-input-search
            v-model:value="keyword"
            placeholder="搜索项目名 / 仓库路径"
            allow-clear
            style="width: 240px"
          />
          <a-button v-if="canManage" type="primary" @click="openForm()">
            新增项目
          </a-button>
        </div>
      </template>
      <a-table
        :columns="[
          { title: '项目', key: 'name' },
          { title: '备注', key: 'remark', width: 148, ellipsis: true },
          { title: '最近尝试', key: 'lastTag', width: 150 },
          { title: '状态', key: 'lastStatus', width: 100 },
          { title: '上次发布', key: 'lastAt', width: 160 },
          { title: '环境操作', key: 'envActions', width: 230 },
          { title: '管理', key: 'manage', width: 170 },
        ]"
        :data-source="filtered"
        :scroll="{ x: 1190 }"
        :loading="loading"
        :pagination="false"
        row-key="id"
        size="middle"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'name'">
            <div class="flex items-center gap-1 font-medium">
              <ProjectFollowStar
                :following="!!record.following"
                :project-id="record.id"
                @change="(following) => (record.following = following)"
              />
              <span class="min-w-0 break-all">{{ record.name }}</span>
            </div>
            <div class="text-muted-foreground break-all text-xs">
              {{ record.repoPath }}
            </div>
          </template>
          <template v-else-if="column.key === 'remark'">
            <a-tooltip v-if="record.remark" :title="record.remark">
              <span class="block max-w-[200px] truncate">{{
                record.remark
              }}</span>
            </a-tooltip>
            <span v-else class="text-muted-foreground">—</span>
          </template>
          <template v-else-if="column.key === 'lastTag'">
            <span v-if="envStat(record).lastTag">
              {{ envStat(record).lastTag }}
            </span>
            <span v-else class="text-muted-foreground text-xs">未发布</span>
            <div
              v-if="env !== 'test' && record.routePending"
              class="text-xs text-amber-600"
            >
              路由待核对
            </div>
            <div
              v-else-if="env === 'prod' && envStat(record).activeColor"
              class="text-muted-foreground text-xs"
            >
              活跃记录 {{ envStat(record).activeTag || '版本待核对' }} ·
              {{ envStat(record).activeColor }}
            </div>
          </template>
          <template v-else-if="column.key === 'lastStatus'">
            <a-badge
              :status="
                (
                  {
                    failed: 'error',
                    running: 'processing',
                    success: 'success',
                    timeout: 'warning',
                  } as Record<string, any>
                )[envStat(record).lastStatus ?? ''] ?? 'default'
              "
              :text="
                (
                  {
                    failed: '失败',
                    running: '进行中',
                    success: '正常',
                    timeout: '超时',
                  } as Record<string, any>
                )[envStat(record).lastStatus ?? ''] ??
                (envStat(record).lastStatus || '—')
              "
            />
          </template>
          <template v-else-if="column.key === 'lastAt'">
            <span class="text-xs">
              {{
                envStat(record).lastReleaseAt
                  ? new Date(envStat(record).lastReleaseAt!).toLocaleString()
                  : '—'
              }}
            </span>
          </template>
          <template v-else-if="column.key === 'envActions'">
            <div class="flex gap-2">
              <a-button
                v-for="act in meta.actions"
                :key="act"
                :loading="
                  act === 'build' && buildingProjectIds.includes(record.id)
                "
                :type="act === 'release' ? 'primary' : 'default'"
                size="small"
                @click="open(act, record)"
              >
                {{ actionLabel[act] }}
              </a-button>
            </div>
          </template>
          <template v-else-if="column.key === 'manage'">
            <a-button size="small" type="link" @click="open('detail', record)">
              详情
            </a-button>
            <a-button
              v-if="canManage"
              size="small"
              type="link"
              @click="openForm(record)"
            >
              编辑
            </a-button>
            <a-popconfirm
              v-if="canManage"
              title="删除项目会同时删除其部署目标配置，确认？"
              @confirm="onDelete(record)"
            >
              <a-button danger size="small" type="link">删除</a-button>
            </a-popconfirm>
          </template>
        </template>
      </a-table>
    </a-card>

    <!-- 项目管理（详情 = 配置/部署目标/容器） -->
    <ProjectDetailDrawer
      :env="env"
      :open="openDrawer === 'detail'"
      :project-id="currentId"
      @changed="load"
      @update:open="(v: boolean) => !v && (openDrawer = '')"
    />

    <!-- 环境操作抽屉 -->
    <BuildDrawer
      :env="env"
      :open="openDrawer === 'build'"
      :project-id="currentId"
      @close="openDrawer = ''"
    />
    <ReleaseDrawer
      v-if="openDrawer === 'release' && currentProject"
      :key="`${env}-${currentProject.id}`"
      :env="env"
      :project-id="currentProject.id"
      :project-name="currentProject.name"
      @close="openDrawer = ''"
      @changed="load"
    />
    <PolicyDrawer
      v-if="env === 'canary'"
      :open="openDrawer === 'policy'"
      :project="currentProject"
      @close="openDrawer = ''"
    />
    <SlotDrawer
      v-if="env === 'test'"
      :open="openDrawer === 'slot'"
      :project="currentProject"
      @close="openDrawer = ''"
    />

    <ProjectForm
      v-if="formOpen"
      :project="editing"
      @close="formOpen = false"
      @saved="onSaved"
    />
  </div>
</template>
