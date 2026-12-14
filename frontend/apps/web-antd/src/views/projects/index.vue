<script lang="ts" setup>
import type { EnvStatus, Project } from '#/api/projects';

import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import { useAccess } from '@vben/access';

import { getProjectsApi } from '#/api/projects';
import ProjectFollowStar from '#/components/project-follow-star.vue';

import ProjectDetailDrawer from '../envs/project-detail-drawer.vue';
import ProjectForm from './project-form.vue';

defineOptions({ name: 'ProjectsOverview' });
const { hasAccessByRoles } = useAccess();
const canManage = computed(() => hasAccessByRoles(['admin', 'superadmin']));

const formOpen = ref(false);
const detailOpen = ref(false);
const currentId = ref<number>();

async function onCreated(createdId?: number) {
  formOpen.value = false;
  keyword.value = '';
  currentId.value = createdId;
  detailOpen.value = !!createdId;
  await load();
}

const router = useRouter();

const loading = ref(false);
const projects = ref<Project[]>([]);
const keyword = ref('');

const filtered = computed(() => {
  const kw = keyword.value.trim().toLowerCase();
  const ordered = projects.value.toSorted(
    (a, b) => Number(!!b.following) - Number(!!a.following),
  );
  if (!kw) return ordered;
  return ordered.filter(
    (p) =>
      p.name.toLowerCase().includes(kw) ||
      (p.repoPath ?? '').toLowerCase().includes(kw),
  );
});

async function load() {
  loading.value = true;
  try {
    projects.value = await getProjectsApi();
  } catch {
    // 拦截器已提示
  } finally {
    loading.value = false;
  }
}

onMounted(load);

function stat(p: Project, env: 'canary' | 'prod' | 'test'): EnvStatus | null {
  return p.envs?.find((e) => e.envType === env) ?? null;
}

const statusText: Record<string, string> = {
  failed: '失败',
  running: '进行中',
  success: '成功',
  timeout: '超时',
};
const statusBadge: Record<string, string> = {
  failed: 'error',
  running: 'processing',
  success: 'success',
  timeout: 'warning',
};

function goEnv(env: 'canary' | 'prod' | 'test', project: number) {
  router.push({ path: `/envs/${env}`, query: { project } });
}
</script>

<template>
  <div class="p-4">
    <a-card>
      <template #title>
        <span class="text-base">项目总览</span>
        <span class="text-muted-foreground ml-2 text-xs font-normal">
          展示各环境最近一次发布尝试，点击项目名查看详情
        </span>
      </template>
      <template #extra>
        <a-space wrap>
          <a-input-search
            v-model:value="keyword"
            placeholder="搜索项目 / 仓库"
            style="width: 240px"
          />
          <a-button v-if="canManage" type="primary" @click="formOpen = true">
            新增项目
          </a-button>
        </a-space>
      </template>
      <a-table
        :columns="[
          { title: '项目', key: 'name' },
          { title: '备注', key: 'remark', width: 148 },
          { title: '正式', key: 'prod', width: 200 },
          { title: '灰度', key: 'canary', width: 180 },
          { title: '测试', key: 'test', width: 180 },
          { title: '操作', key: 'actions', width: 150 },
        ]"
        :data-source="filtered"
        :scroll="{ x: 1110 }"
        :loading="loading"
        :pagination="false"
        row-key="id"
        size="middle"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'name'">
            <div class="flex items-center gap-1">
              <ProjectFollowStar
                :following="!!record.following"
                :project-id="record.id"
                @change="(following) => (record.following = following)"
              />
              <router-link :to="`/projects/${record.id}`" class="font-medium">
                {{ record.name }}
              </router-link>
            </div>
            <div class="text-muted-foreground text-xs">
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
          <template v-else-if="column.key === 'prod'">
            <template v-if="stat(record, 'prod')">
              <div class="flex items-center gap-1">
                <a-badge
                  :status="
                    statusBadge[stat(record, 'prod')!.lastStatus] ?? 'default'
                  "
                  :text="statusText[stat(record, 'prod')!.lastStatus] ?? '—'"
                />
              </div>
              <div class="text-muted-foreground text-xs">
                {{ stat(record, 'prod')!.lastTag }} ·
                {{
                  stat(record, 'prod')!.lastReleaseAt
                    ? new Date(
                        stat(record, 'prod')!.lastReleaseAt!,
                      ).toLocaleString()
                    : ''
                }}
              </div>
              <div v-if="record.routePending" class="text-xs text-amber-600">
                路由待核对
              </div>
              <div
                v-else-if="stat(record, 'prod')!.activeColor"
                class="text-muted-foreground text-xs"
              >
                活跃记录 {{ stat(record, 'prod')!.activeTag || '版本待核对' }} ·
                {{ stat(record, 'prod')!.activeColor }}
              </div>
            </template>
            <span v-else class="text-muted-foreground text-xs">未发布</span>
          </template>
          <template v-else-if="column.key === 'canary'">
            <template v-if="stat(record, 'canary')">
              <a-badge
                :status="
                  statusBadge[stat(record, 'canary')!.lastStatus] ?? 'default'
                "
                :text="stat(record, 'canary')!.lastTag || '—'"
              />
            </template>
            <span v-else class="text-muted-foreground text-xs">未发布</span>
          </template>
          <template v-else-if="column.key === 'test'">
            <template v-if="stat(record, 'test')">
              <a-badge
                :status="
                  statusBadge[stat(record, 'test')!.lastStatus] ?? 'default'
                "
                :text="stat(record, 'test')!.lastTag || '—'"
              />
            </template>
            <span v-else class="text-muted-foreground text-xs">未发布</span>
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-button
              size="small"
              type="link"
              @click="goEnv('prod', record.id)"
            >
              正式环境
            </a-button>
            <a-button
              size="small"
              type="link"
              @click="goEnv('test', record.id)"
            >
              测试环境
            </a-button>
          </template>
        </template>
      </a-table>
    </a-card>
    <ProjectForm v-if="formOpen" @close="formOpen = false" @saved="onCreated" />
    <ProjectDetailDrawer
      v-model:open="detailOpen"
      :project-id="currentId"
      @changed="load"
    />
  </div>
</template>
