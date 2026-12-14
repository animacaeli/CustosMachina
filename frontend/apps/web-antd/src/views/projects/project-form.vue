<script setup lang="ts">
import type { Project } from '#/api/projects';

import { computed, reactive, ref, watch } from 'vue';

import { message } from 'ant-design-vue';

import { createProjectApi, updateProjectApi } from '#/api/projects';

const props = defineProps<{ project?: Project }>();
const emit = defineEmits<{ close: []; saved: [createdId?: number] }>();
const saving = ref(false);
const form = reactive({
  defaultBranch: props.project?.defaultBranch ?? 'main',
  name: props.project?.name ?? '',
  provider: props.project?.provider || 'gitea',
  remark: props.project?.remark ?? '',
  repoPath: props.project?.repoPath ?? '',
  repoUrl: props.project?.repoUrl ?? '',
});
const providerOptions = [
  { label: 'gitea', value: 'gitea' },
  { label: 'gitee', value: 'gitee' },
];
const repoUrlPlaceholder = computed(() =>
  form.provider === 'gitee'
    ? 'https://gitee.com/org/repo'
    : 'https://gitea.internal/org/repo',
);

function pathFromUrl(value: string) {
  try {
    const { pathname, protocol } = new URL(value);
    if (!['http:', 'https:'].includes(protocol)) return '';
    const parts = pathname.split('/').filter(Boolean);
    if (parts.length < 2) return '';
    return parts
      .slice(-2)
      .join('/')
      .replace(/\.git$/i, '');
  } catch {
    return '';
  }
}

// 手工修正过的路径优先。编辑已有项目时不联动修改保存过的仓库路径。
watch(
  () => form.repoUrl,
  (url, before) => {
    if (
      props.project ||
      (form.repoPath && form.repoPath !== pathFromUrl(before))
    )
      return;
    form.repoPath = pathFromUrl(url);
  },
);

async function submitForm() {
  if (saving.value) return;
  if (!form.name.trim() || !form.repoUrl.trim() || !form.repoPath.trim()) {
    message.warning('请填写项目名、仓库地址与仓库路径');
    return;
  }
  saving.value = true;
  try {
    if (props.project) {
      await updateProjectApi(props.project.id, { ...form });
      message.success('已更新项目');
      emit('saved');
    } else {
      const created = await createProjectApi({ ...form });
      message.success('创建成功，请在详情里完成部署目标与通知配置');
      emit('saved', created.id);
    }
  } catch {
    // 请求拦截器已提示，保留表单供修正。
  } finally {
    saving.value = false;
  }
}
</script>

<template>
  <a-modal
    open
    :title="project ? '编辑项目' : '新增项目'"
    :confirm-loading="saving"
    :cancel-button-props="{ disabled: saving }"
    :closable="!saving"
    :mask-closable="false"
    :keyboard="!saving"
    @cancel="emit('close')"
    @ok="submitForm"
  >
    <a-form layout="vertical" style="padding-top: 0.5rem">
      <a-form-item label="项目名" required>
        <a-input v-model:value="form.name" placeholder="如 custos-machina" />
      </a-form-item>
      <a-form-item
        label="Git 托管"
        extra="决定 CI 引擎：gitea → gitea Actions；gitee → Jenkins"
      >
        <a-radio-group
          v-model:value="form.provider"
          :options="providerOptions"
          option-type="button"
        />
      </a-form-item>
      <a-form-item label="仓库地址" required>
        <a-input
          v-model:value="form.repoUrl"
          :placeholder="repoUrlPlaceholder"
        />
      </a-form-item>
      <a-form-item
        label="仓库路径"
        required
        extra="使用组织名/仓库名，路径与仓库地址不同时可手动修改"
      >
        <a-input v-model:value="form.repoPath" placeholder="org/repo" />
      </a-form-item>
      <a-form-item label="默认分支">
        <a-input v-model:value="form.defaultBranch" />
      </a-form-item>
      <a-form-item label="备注" extra="用途 / 负责人等，纯展示">
        <a-textarea
          v-model:value="form.remark"
          :maxlength="255"
          :rows="2"
          show-count
        />
      </a-form-item>
    </a-form>
  </a-modal>
</template>
