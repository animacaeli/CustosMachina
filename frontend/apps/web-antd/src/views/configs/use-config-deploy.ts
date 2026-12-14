import type { ConfigFile, DeployConfigInput } from '#/api/configs';

import { computed, shallowRef } from 'vue';

import { message, Modal } from 'ant-design-vue';

import { deployConfigApi } from '#/api/configs';
import { extractErrMsg } from '#/utils/extract-err';

interface Preview {
  action: string;
  file: ConfigFile;
  project?: string;
  revision: string;
}

// 确认框和请求体共用一份快照。列表替换、切换文件或重新读取内容后，旧确认失效。
export function useConfigDeploy(
  preview: () => null | Preview,
  onSuccess: (id: number) => Promise<void>,
) {
  const deploying = shallowRef(0);
  const current = computed(preview);
  const canDeploy = computed(() => !!current.value && !deploying.value);

  function confirmDeploy() {
    const snapshot = current.value;
    if (!snapshot || !canDeploy.value) return;
    const { action, file, project, revision } = snapshot;
    const { id, name } = file;
    const expected: DeployConfigInput = {
      applyAction: file.applyAction,
      applyTarget: file.applyTarget,
      projectId: file.projectId,
      relPath: file.relPath,
      renderedPath: file.renderedPath || file.path,
      revision,
      serverId: file.serverId,
    };
    Modal.confirm({
      title: `下发「${name}」的已保存版本？`,
      content: `${project} · ${expected.relPath} → 主机 #${expected.serverId} · ${expected.renderedPath}（${action}）`,
      okText: '确认下发',
      onOk: async () => {
        if (!canDeploy.value || snapshot !== current.value || !revision) {
          message.warning('配置已变化或缺少版本信息，请刷新后重新确认');
          return;
        }
        deploying.value = id;
        try {
          await deployConfigApi(id, expected);
          message.success('已下发（旧文件已备份 .bak.时间戳）');
          await onSuccess(id);
        } catch (error) {
          message.error(extractErrMsg(error, '下发失败'));
        } finally {
          deploying.value = 0;
        }
      },
    });
  }

  return { canDeploy, confirmDeploy, deploying };
}
