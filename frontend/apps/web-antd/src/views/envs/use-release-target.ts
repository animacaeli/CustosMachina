import type { EnvTarget } from '#/api/projects';

import { computed, shallowRef } from 'vue';

import { getProjectApi } from '#/api/projects';
import { getPassedTagsApi } from '#/api/release';

// 抽屉按项目和环境挂载，每次打开都要重新选标签并核对目标。
export function useReleaseTarget(projectId: number, env: EnvTarget['envType']) {
  const target = shallowRef<EnvTarget>();
  const passedTags = shallowRef<string[]>([]);
  const selectedTag = shallowRef<string>();
  const checking = shallowRef(false);
  const problem = shallowRef('');
  const targetLabel = computed(() => {
    const t = target.value;
    if (!t) return '';
    return t.runtime === 'k3s'
      ? `k3s 集群 #${t.clusterId}`
      : `Compose 主机 #${t.serverId}`;
  });

  async function checkTarget() {
    if (checking.value) return;
    checking.value = true;
    selectedTag.value = undefined;
    target.value = undefined;
    passedTags.value = [];
    problem.value = '';
    try {
      const [{ project, targets }, tags] = await Promise.all([
        getProjectApi(projectId),
        getPassedTagsApi(projectId, env),
      ]);
      if (project.routePending && env !== 'test') {
        problem.value =
          '路由变更进行中或待核对。请先检查发布记录和实际入口，再重新检查。';
        return;
      }
      const binding = targets?.find(
        (t) => t.projectId === projectId && t.envType === env,
      );
      passedTags.value = [...new Set(tags)];
      if (
        !binding ||
        !(binding.runtime === 'k3s' ? binding.clusterId : binding.serverId)
      ) {
        problem.value = '尚未绑定部署目标，请在项目详情中配置当前环境。';
        return;
      }
      target.value = binding;
    } catch {
      problem.value = '无法核对部署目标或构建标签，请重试。';
    } finally {
      checking.value = false;
    }
  }
  return {
    checkTarget,
    checking,
    passedTags,
    problem,
    selectedTag,
    target,
    targetLabel,
  };
}
