# compose 部署约定与 nginx 接入规范

> 以下说明适用于 v0.16.0。由 v0.15.0 升级时，先按第二节准备业务入口。未配置探测地址时，平台会在切流前停止。k3s 和测试槽位不使用这项检查。

## 一、隔离域命名（平台管理，业务方不取名）

| 域名 | 用途 | 生成处 |
|---|---|---|
| `<proj>-prod-blue` / `<proj>-prod-green` | 正式环境蓝绿双域 | release 蓝绿发布 |
| `<proj>-<灰度标签>` | 版本化灰度域，如 `demo-canary-20261214-ab` | release 灰度发布 |
| `<proj>-<slot>` | 测试槽位，如 `demo-dev1`。兼容旧名 `<proj>-test-<slot>` | slots 模块 |

`<proj>` 为项目名经 `strx.NormalizeName` 归一化（小写、非法字符转 `-`）。
所有 compose 文件落目标机 `/opt/custos-machina/compose/<域名>/compose.yaml`。

## 二、nginx 接入约定

平台负责生成一个 http 级片段。宿主 nginx 引用 `/opt/custos-machina/canary/<proj>.conf`，名为 `nginx` 的容器使用 `/etc/nginx/conf.d/<proj>.conf`。**不要手工编辑平台片段。** 业务 server、证书和探测地址由部署方维护。

### 1. external network（既定接入规范）

nginx 容器与业务容器必须在同一 docker external network，nginx 才能按容器名解析 upstream：

```yaml
# 业务的 compose 文件
networks:
  default:
    name: custos-shared
    external: true
```

### 2. upstream 用容器名

compose 项目 `<proj>-prod-blue` 的 `server` 服务容器名为 `<proj>-prod-blue-server-1`。
平台渲染的 conf 中：

```nginx
upstream <proj>-prod-upstream { server <proj>-prod-blue-server-1:80; }  # 活跃颜色域
upstream <proj>-canary-upstream { server <proj>-<灰度标签>-server-1:80; }   # 有灰度策略时
```

示例使用旧版 `server` 服务名称。占位符模板通常生成 `<域名>-1`，转正后的正式入口为 `<proj>-prod-1`。排查时以部署返回的入口容器和实际 nginx upstream 为准。历史单灰度域 `<proj>-canary` 仍可能存在。遇到路由待核对时，按[维护期操作说明](maintenance-progress.md#路由待核对时如何处理)核对后再清理。

### 3. 业务入口探测

蓝绿、灰度、转正、策略发布共用这项检查。平台通过 SSH 在目标主机发请求。以下示例假设项目名为 `demo`，正式与灰度共用一台主机及业务入口。

1. 在目标主机准备 `curl`、Docker 和可读的 `/opt/custos-machina/canary/demo.probe`。文件只写一行，例如 `https://app.example.com/health`。该 URL 应使用业务虚拟主机、真实业务代理规则和无副作用的 GET 路径。不要填凭据、查询参数、跳转页、静态成功页或 18999 诊断入口。
2. 确认业务端口能从主机的 `127.0.0.1` 访问。容器模式需要将该端口发布给主机。请求保留原域名、Host 及 TLS 校验，忽略代理环境变量。业务容器须使用独立 Docker IPv4 地址，在 80 端口接收来自 nginx 的请求。
3. 将下列指令合入现有业务 location。平台片段在 http 上下文定义变量。使用带标点的项目名时，变量前缀将下划线、短横线和点分别编码为 `_5f`、`_2d`、`_2e`，例如 `api-v2` 使用 `$api_2dv2_route`。平台文件首行也会列出实际变量名。

```nginx
server {
    listen 443 ssl;
    server_name app.example.com;
    # 沿用业务证书等配置
    location / {
        proxy_pass http://$demo_route;
        proxy_set_header X-Custos-Probe "";
        proxy_hide_header X-Custos-Route;
        add_header X-Custos-Route $demo_receipt always;
    }
}
```

首次接入时，需要让新业务配置和平台生成的变量一起通过 nginx 校验。先在隔离环境演练。升级窗口内保留原配置副本，将新 server 文件准备在磁盘，等平台写入对应片段后统一执行校验和 reload。不要在变量尚未定义时单独加载新 server。核对现有的 `proxy_set_header` 和 `add_header` 继承规则，保留原业务所需的请求头与响应头。探测路径须绕过缓存。

**切流判据**　每次渲染都会生成新的探测键和配置标识。普通请求不会得到探测头。探测请求的 `X-Custos-Route` 必须同时包含本轮配置标识和 nginx 实际连接的 `$upstream_addr`，地址必须匹配运行中目标容器的 IP 和端口，响应须为 2xx。请求头策略会发送匹配请求。比例策略使用固定抽样键覆盖正式和灰度分桶，正常用户仍按原地址与 User-Agent 分流。100% 灰度时额外探测正式后端的可回切性。无分流时只探测正式入口，灰度候选单独检查容器健康。

同一项目的请求头规则共用一个键，可以匹配多个值。键名可用英文字母、数字与连字符，`Host` 和 `X-Custos-Probe` 保留。升级前请核对已有规则。管理员显式发布后才会更新分流快照。

**故障处理**　预检失败时尚未写入 nginx。发出变更后，探测不一致、超时、断连或落库失败都会保留现场并阻断该项目的路由变更。按[待核对处理流程](maintenance-progress.md#路由待核对时如何处理)确认后再清理。探测覆盖配置的单个业务入口，外部 DNS、CDN、其他域名和多机负载均衡仍需单独验收。

诊断入口 `canary-test.<proj>.local:18999` 仅用于排查路由。它不能替代业务入口探测。

### 4. 为什么不做运行时 resolver 解析

蓝绿/灰度切换都是**整份重写 conf + reload**：reload 后 nginx 对 upstream 容器名重新解析，
不需要 `resolver 127.0.0.11` 运行时解析方案（该方案对 upstream 内 server 域名不生效，
是常见踩坑点）。顺序约定：**先起新容器、再写 conf**——`nginx -t` 天然拦截引用了
不存在容器的残缺配置。

## 三、蓝绿接入自查清单（项目侧）

1. 入口走反代，不占宿主端口（仅暴露容器网络）；
2. `server` 服务定义 healthcheck（蓝绿健康门禁依赖它：全部容器 running 且
   定义了 healthcheck 的必须 healthy，超时 3 分钟判失败、发布中止）；
3. 无状态（会话外置到 Redis/DB）——双颜色域共存期共用存储；
4. 应用处理 SIGTERM 优雅退出（drain 窗口默认 30 秒）；
5. 长连接（SSE/WebSocket）客户端必须实现重连——drain 超时后旧颜色域销毁，长连接被硬切；
6. DB 迁移只加不改不删（加表/加可空列）——否则回滚（重新发布旧 tag）可能不兼容旧代码，
   需人工评估。
7. 已按第二节配置业务入口、探测地址与上游地址回执，已验证脚本能通过 SSH 从业务请求核对容器。

## 四、compose 期能力边界（不自建清单）

以下能力 compose 期**不做**（做了就是自建半个 K8s），见计划文档第一节：

- 滚动更新（以蓝绿的"整体切换"替代；实例级滚动等 k3s Deployment）；
- 服务发现/网络（external network + 容器名，属文档约定非代码问题）；
- nginx 全量管理（只管 `<proj>.conf` 整份 + 上述变量；ingress 等 k3s 期换 ingress）；
- 多机调度（单机 compose；触发判据满足后转 k3s 主线）。

## 五、定时任务产品边界与约定（2026-09-28 产品评审补）

1. **时区**：调度与"未来 5 次执行时间"预览均按**平台服务器本地时区**计算；
   目标机容器内时区与调度无关（平台到点起容器），业务内的时间逻辑自带时区处理。
2. **脚本内禁止明文密码**：run 载体 + docker --network 直连业务库的路线，
   连接凭据必须经环境变量注入或走 compose-run 载体（连接串在 compose env 里）。
   脚本内容会落库、留痕、审计，明文密码等于入库。
3. **维护窗口**：蓝绿发布的 drain/切换窗口与定时任务无自动互斥——**发布前
   建议暂停相关写数据的任务**（任务列表关闭启用开关），发布后恢复。平台暂不
   做"发布期间自动暂停"，避免隐式行为。
4. **多主机任务**：一个任务绑定一台主机；同一脚本跑多台需建多个任务
   （当前有意为之的简单性，多主机编排等 k3s CronJob）。
5. **脚本版本**：脚本修改立即生效于所有绑定任务，无版本回滚——编辑时平台
   会提示"被 N 个任务引用"。重要脚本建议纳入业务仓库（compose-run 子命令）
   而非平台内联维护。
6. **运行记录保留期 90 天**：到期自动清理（含目标机上的全量输出文件）；
   需要长期留痕的统计结果请在脚本内自行落库/落文件。
7. **失败重试**：任务可配 0-3 次失败重试（间隔 5 分钟）；错失（平台不可用
   期间）仍为跳过不补跑，两者语义不同。

## 六、外层代理与可信链（P5 M1 起）

- 平台限速/审计按 `ClientIP` 取值，gin 可信代理默认 `127.0.0.1,::1,10/8,172.16/12,192.168/16`（`CUSTOS_HTTP_TRUSTED_PROXIES` 可覆盖）。
- **宿主机 nginx 反代到容器 80 时必须设置** `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`——否则平台看到的来源是 docker 网关 IP，登录限速会把全部用户聚成一个桶。
- CORS 默认同源（不回 CORS 头）；跨域部署显式配置 `CUSTOS_CORS_ORIGINS` 白名单。

## 七、蓝绿适用性边界（真机 dogfood 教训，2026-10-02）

- **蓝绿要求双颜色域并存**：compose 里固定 `container_name` 或固定宿主端口映射
  （如 `5080:5080`）的服务**不适合蓝绿**——新颜色域创建容器即与活跃域冲突
  （真机实例：OpenObserve 单实例 5080 直连，green 域 `Conflict: container name
  "/obs-openobserve" already in use`，发布失败但失败域自动销毁、活跃域无损）。
- 这类"直连宿主端口的单实例服务"用**原位更新**：资源管理 → compose 部署
  （同名项目 `up -d --force-recreate`，同卷保数据），或为服务补 healthcheck
  并走 nginx 反代后迁回蓝绿。
- compose 部署 `--force-recreate` 是强制的：bind 挂载的伴随配置（vector.yaml 等）
  改动依赖容器重建才生效。
- 日志采集类组件（vector）过滤 `middlewares::access_log` 签名行是默认模板行为：
  采集目标（O2）自身的访问日志回流会形成每秒一条的无限自激环。

## 八、k3s 载体约定（P8-M3 起，双轨部署）

项目部署目标（环境管理 → 项目详情）二选一，**同库共存、互不干扰**：

| | compose 载体（原路径） | k3s 载体 |
|---|---|---|
| 部署通道 | SSH 到目标主机（§一/§二约定全部适用） | 集群 API（kubeconfig AES 落库，**零 SSH**） |
| 命名域 | `/opt/custos-machina/compose/<域名>/` | namespace `custos-<项目ID>-<环境>`；对象带 `custos-machina/managed` 标签 |
| 蓝绿 | 双颜色域 + nginx conf 切换 | 原生 rollout（readiness 门控），回滚=revision 回写 |
| 灰度 | split_clients 权重 | Ingress canary annotation 权重（热生效） |
| 域名 | `<proj>.conf` 整份管理 | Ingress host=`<项目名>-<环境>.<集群域名后缀>`（集群管理页配置后缀） |

- **k3s 项目不走本文 §一/§二**：不落 compose 文件、不写 nginx conf——平台只调 K8s API。
- compose 文件仍是**部署描述唯一真相源**（k3s 载体下由翻译器转换为 Deployment/Service/Ingress：主服务 + sidecar 同 Pod；未知字段宽容忽略）。
- 观测栈：k3s 集群经管理后台一键部署 DaemonSet（node-exporter + fluent-bit）；fluent-bit 输入为 `/var/log/pods`（containerd），与 compose 期 docker.sock 形态不同但 O2 输出语义一致。
- 集群侧前置：ingress-nginx（RBAC 需含 endpointslices/secrets，否则 404）；国内镜像源建议阿里云 google_containers + daocloud 兜底（详见 research-k3s-spike.md §二）。
