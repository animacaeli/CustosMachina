/** 配置文件管理（P5 M4） */
import { requestClient } from '#/api/request';

export interface ConfigFile {
  applyAction: 'http' | 'none' | 'restart' | 'sighup';
  applyTarget: string;
  createdAt: string;
  format: 'env' | 'ini' | 'json' | 'toml' | 'yaml';
  hasContent: boolean;
  id: number;
  name: string;
  path: string;
  /** {env} 占位符渲染后的实际下发路径（无占位符=path 原样；后端统一下发） */
  renderedPath: string;
  /** 项目归属与层级路径（首段=prod 或槽位名 devN；canary 引用 prod 无目录） */
  projectId: number;
  relPath: string;
  remark: string;
  serverId: number;
}

export interface SaveConfigFileInput {
  applyAction: 'http' | 'none' | 'restart' | 'sighup';
  applyTarget?: string;
  format: 'env' | 'ini' | 'json' | 'toml' | 'yaml';
  /** 新建时可带初始内容 */
  content?: string;
  name: string;
  path: string;
  projectId?: number;
  /** 层级路径（首段=prod 或槽位名；留空=旧形态） */
  relPath?: string;
  remark?: string;
  serverId: number;
}

export interface ConfigVersion {
  createdAt: string;
  createdBy: string;
  hash: string;
  hasContent: boolean;
  id: number;
  source: 'deploy' | 'edit' | 'rollback';
}

export async function getConfigFilesApi() {
  return requestClient.get<ConfigFile[]>('/config-files');
}

export async function createConfigFileApi(data: SaveConfigFileInput) {
  return requestClient.post<ConfigFile>('/config-files', data);
}

export async function updateConfigFileApi(
  id: number,
  data: SaveConfigFileInput,
) {
  return requestClient.put(`/config-files/${id}`, data);
}

export async function deleteConfigFileApi(id: number) {
  return requestClient.delete(`/config-files/${id}`);
}

/** 按层级前缀批量删除（目录树右键「删除」）：删该前缀下全部文件及版本链 */
export async function deleteConfigDirApi(
  projectId: number,
  relPath: string,
  expectedIds: number[],
) {
  return requestClient.delete<{ deleted: number }>('/config-files/dir', {
    data: { projectId, relPath, expectedIds },
  });
}

export async function getConfigContentApi(id: number, reveal = false) {
  return requestClient.get<{
    content: string;
    masked: boolean;
    revision: string;
    sensitive: boolean;
  }>(`/config-files/${id}/content`, { params: reveal ? { reveal: true } : {} });
}

export async function saveConfigContentApi(id: number, content: string) {
  return requestClient.put(`/config-files/${id}/content`, { content });
}

export type DeployConfigInput = Pick<
  ConfigFile,
  | 'applyAction'
  | 'applyTarget'
  | 'projectId'
  | 'relPath'
  | 'renderedPath'
  | 'serverId'
> & { revision: string };

export async function deployConfigApi(id: number, data: DeployConfigInput) {
  return requestClient.post(`/config-files/${id}/deploy`, data);
}

export async function getConfigVersionsApi(id: number) {
  return requestClient.get<ConfigVersion[]>(`/config-files/${id}/versions`);
}

export async function getConfigVersionContentApi(
  fileId: number,
  versionId: number,
  reveal = false,
) {
  return requestClient.get<{ content: string; masked: boolean }>(
    `/config-files/${fileId}/versions/${versionId}`,
    { params: reveal ? { reveal: true } : {} },
  );
}

export async function rollbackConfigApi(id: number, versionId: number) {
  return requestClient.post(`/config-files/${id}/rollback`, { versionId });
}

/** 环境同步：源环境（可选子前缀）内容完整同步到目标环境；warnings=路径
 * 不含 {env} 占位符且同主机的覆盖风险提示（不阻断） */
export async function envSyncConfigApi(data: {
  projectId: number;
  sourceEnv: string;
  subPath?: string;
  targetEnv: string;
}) {
  return requestClient.post<{
    created: number;
    updated: number;
    warnings: string[];
  }>('/config-files/env-sync', data);
}

/** AgileConfig 式合并视图：项目×环境聚合最终生效配置（只读预览） */
export interface MergedConfig {
  body: string;
  files: number;
  format: string;
  version: string;
}

export async function getMergedConfigApi(
  projectId: number,
  env: string,
  format: 'json' | 'yaml' = 'json',
  reveal = false,
) {
  return requestClient.get<MergedConfig>('/config-files/merged', {
    params: {
      env,
      format,
      project_id: projectId,
      ...(reveal ? { reveal: true } : {}),
    },
  });
}
