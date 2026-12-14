import { requestClient } from '#/api/request';

export interface ReleaseItem {
  color: '' | 'blue' | 'green';
  drainSecs?: number;
  createdAt: string;
  durationSecs: number;
  envType: 'canary' | 'prod' | 'test';
  id: number;
  output: string;
  projectId: number;
  releaseBy: string;
  rollbackOf: null | number;
  runtime: string;
  serverId: number;
  status: 'failed' | 'running' | 'success';
  tag: string;
}

export async function getReleasesApi(params: {
  env: string;
  page: number;
  projectId: number;
  size: number;
}) {
  return requestClient.get<{ items: ReleaseItem[]; total: number }>(
    '/releases',
    {
      params,
    },
  );
}

/** 已通过 CI 的标签（发布下拉用） */
export async function getPassedTagsApi(projectId: number, env: string) {
  return requestClient.get<string[]>('/releases/passed-tags', {
    params: { env, projectId },
  });
}

/** 单条发布记录，供蓝绿和灰度发布轮询。 */
export async function getReleaseApi(id: number) {
  return requestClient.get<ReleaseItem>(`/releases/${id}`);
}

/** 正式环境蓝绿活跃色（空 = 未启用蓝绿；promoted = 已转正的稳态容器名） */
export async function getActiveColorApi(projectId: number) {
  return requestClient.get<{ color: string; promoted: string }>(
    '/releases/active-color',
    { params: { projectId } },
  );
}

/** 转正：活跃色容器 rename 为稳态 <proj>-prod-1 + conf 恒定名（命名统一批 3） */
export async function promoteReleaseApi(projectId: number) {
  return requestClient.post('/releases/promote', { projectId });
}

export async function createReleaseApi(data: {
  drainSecs?: number;
  expectedTarget: { clusterId: number; runtime: string; serverId: number };
  envType: string;
  projectId: number;
  tag: string;
}) {
  return requestClient.post<ReleaseItem>('/releases', {
    ...data,
    async:
      data.envType === 'canary' && data.expectedTarget.runtime === 'compose',
  });
}

/** compose 服务实例伸缩 */
export async function scaleComposeApi(
  serverId: number,
  data: { path: string; project: string; replicas: number; service: string },
) {
  return requestClient.post<{ output: string }>(
    `/server-compose/${serverId}/scale`,
    data,
  );
}

/** 服务器容器列表（含 compose 项目/服务/文件标签，项目视图过滤用） */
export interface ProjectContainer {
  composeFile?: string;
  composeProject?: string;
  composeService?: string;
  id: string;
  image: string;
  name: string;
  state: string;
  status: string;
}

export async function getServerContainersApi(serverId: number) {
  return requestClient.get<ProjectContainer[]>(
    `/server-containers/${serverId}`,
  );
}

/** 容器日志（tail 模式，JSON 行数组） */
export async function getContainerLogsApi(serverId: number, cid: string) {
  return requestClient.get<string[]>(
    `/server-containers/${serverId}/${cid}/logs`,
    {
      params: { tail: 200 },
    },
  );
}
