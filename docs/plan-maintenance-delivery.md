# CustosMachina 维护期交付与生态接入计划

> 初稿基线为 v0.15.0（`7fb22ed`）。2026-12-14 更新。P0 按原计划分项验收，蓝绿和灰度共用同一套保护，随 v0.16.0 一起交付。详见[当前状态](status.md)和[实施记录](maintenance-progress.md)。

CustosMachina 面向使用自建 Git、CI 和部署环境的中小团队。先验证现有 Compose 发布和 SQLite 自备份的可靠性，再用一个真实项目打通构建详情到安装包下载。后续按实际接入障碍补足 Git 与 CI 组合、镜像追溯和外部告警接入。

沿用单实例和单镜像部署。Git 托管负责源代码，Jenkins 或 Gitea Actions 负责编译、测试和签名，已有镜像仓库负责保存镜像。平台提供统一的构建记录、项目权限、交付入口和操作审计。集成按需启用，默认部署保持零新增必装服务。本计划的范围以现有引擎和协议为限，不引入独立制品库、消息队列、自建 Runner 或 GitOps 控制器。AI 保持建议模式。

| 优先级 | 交付项 | 启动条件 | 完成标志 |
|---|---|---|---|
| P0 | Compose 正式蓝绿、灰度发布与 SQLite 自备份 | 维护期优先处理 | 正式并发发布和灰度切流失效时保住实际入口，在线备份可在全新实例恢复 |
| P1 | 安装包制品 | 确定一个真实项目、现有 Jenkins 作业和负责验收的测试人员 | 按具体构建下载并安装，同一 tag 重跑后仍能取到各自的包 |
| P1 | Git 与 CI 接入及 Jenkins 模板初始化 | 有新项目需要按模板接入 Jenkins，或现有组合阻塞真实项目 | 新项目可自动创建并绑定作业，首次符合条件的推送能触发构建，既有接入通过回归 |
| P1 | 服务发布追溯 | P0 正式发布修复通过，试点流水线可报告推送的镜像 digest 和检出 SHA | 测试与正式引用同一构建、镜像 digest 和 Compose 版本，移动 Git 与镜像 tag 后仍能回滚 |
| P2 | 外部告警与 k3s 发布预检 | 有一个实际告警来源或一份真实迁移配置 | 外部告警进入现有通知路由，发布前列出转换会忽略的字段 |

## P0 发布与备份可靠性

按 [维护期可靠性专项](plan-maintenance-reliability.md) 的任务和验收矩阵实施。开工时在当前代码上复现并发选色、切流异常、SQLite 活库复制等七项问题。正式蓝绿先验收，灰度切流复用其项目锁和待核对机制后单独验收。[蓝绿候选选择](../backend/internal/modules/release/bluegreen.go#L141) · [灰度清理与切流](../backend/internal/modules/release/service.go#L327) · [SQLite 自备份](../backend/internal/modules/backup/runner.go#L109) · [手动触发](../backend/internal/modules/backup/service.go#L349)

- **正式蓝绿。** 持有项目锁后读取活跃状态、选择候选颜色并记录。验收同项目连续受理的两个请求，确认后一个任务使用前一个任务切流后的状态。健康检查通过并确认切流后保存完整活跃状态。远端 reload 前用现有数据库记录待核对阶段。确认未切流时保留旧入口，确认已切流但落库失败时保留正在接流量的新服务。结果未知时保留两侧服务，同项目的排队发布、重试、转正和灰度配置写入均须等入口核对完成，重启后遵守相同规则。
- **灰度发布。** 在同一项目锁下部署候选、确认路由切换、提交活跃状态，再清理旧灰度域。验收旧灰度仍有流量时，配置渲染或 nginx reload 失败仍能保留旧域，发布记录反映实际结果。遇到结果未知，按同样的待核对流程处理。在隔离 Compose/nginx 环境验证实际入口和灰度流量去向。
- **备份。** 使用 SQLite 一致性快照归档，为同一任务的手动和调度入口共用互斥。完成条件是在持续写入场景下生成备份，恢复到空目录和新实例，验证库完整性、账号登录、项目配置和凭据解密，并覆盖并发触发和旧备份格式。分别记录备份运行结果和恢复演练结果。
- **发版。** 各项修复带上对应回归，可独立交付补丁。涉及通用数据库写法或迁移时，验证 SQLite、MySQL 和 PostgreSQL 的兼容性。配置页拆分和一般文档整理沿用原专项排期。

## P1 安装包制品

继承 [制品预案](design-artifact-management.md) 的按需启动条件和按构建记录多文件的设计。本计划将首版文件来源定为 **Jenkins 现有归档**。归档文件的保留期取决于 Jenkins。独立留存作为后续选项，以测试周期长于现行归档保留期，或历史交付件必须脱离 Jenkins 保留为触发条件。

试点优先选已有流水线的项目。Android 用一个可装机的 APK 验收，AAB 可作为同一次构建的上架文件。Wails v3 用团队实际交付的一个目标系统和架构验收。打包节点、签名、公证和上架由原流水线管理。开工前记录 Jenkins 版本、作业、触发方式、归档保留期及实际文件大小。[Android 命令行构建](https://developer.android.com/build/building-cmdline) · [Wails v3 打包](https://v3.wails.io/guides/build/building/) · [Jenkins 归档步骤](https://www.jenkins.io/doc/pipeline/steps/core/#archiveartifacts-archive-the-artifacts)

1. **绑定具体运行。** 试点作业的每次运行都从 Jenkins 受信步骤发送完成事件，首次执行和重跑采用同一入口。事件只提供运行元数据，文件由 Jenkins 归档。服务端核对项目允许的实例、作业、构建号、实际检出 SHA 和 Git ref。以项目、实例、作业和构建号建立数据库唯一约束，重复和乱序事件仍归到各自运行。归档或构建终态尚未就绪时保留待核对记录，复用现有任务调度重查。回传凭据仅用于本项目登记构建，保存在 Jenkins 受信步骤，分支构建脚本接触不到。[现有 Jenkins 定位](../backend/internal/modules/ci/jenkins.go#L80) · [Jenkins Remote Access API](https://www.jenkins.io/doc/book/using/remote-access-api/)
2. **区分构建用途。** 首版按试点选择版本 tag 或内测分支。从项目页进入构建详情即可取包。试点项目通过配置明确制品作业和可提供部署资格的服务作业。两种记录即便 ref 相同也有各自的来源和用途。接入试点后，旧 tag webhook 与轮询只按配置的服务作业登记、更新可发布记录。标签候选查询和实际发布都核验同一条服务构建资格，存量项目的原路径按回归用例验证。[现有标签入口](../backend/internal/modules/ci/service.go#L347) · [发布校验](../backend/internal/modules/release/service.go#L259) · [候选查询](../backend/internal/modules/release/service.go#L421)
3. **提供构建详情与下载。** 显示运行、提交、归档文件、大小和可用状态。流水线生成 SHA-256 时展示该值及来源。下载校验项目及文件权限，由服务端按记录保存的原 Jenkins 实例标识、作业、构建号和归档清单流式转发，并记录下载操作。替换 Jenkins 实例或作业时，历史记录仍使用原来源。原来源无法读取时显示不可用。下载地址来自已配置的 Jenkins 与受信归档存储，跨域时不转发 Jenkins 凭据。短时票据若启用，绑定具体文件和下载动作。保留曾确认的文件清单，区分归档尚未就绪、上游暂时不可达和原有文件已不可取。用试点的最大文件验证反代、慢速连接和并发下载。
4. **验证后再决定存储。** 试点完成后记录保留期、流量及下载失败原因。确需独立留存时，首批只接试点已有的本地目录或 S3 中的一种，按项目设置容量与保留期。用现有数据库保存同步状态，后台流式复制、验证 SHA-256、失败重试，并保留过期记录。复制与 CI 状态轮询独立。复用现有存储实现时，单独处理文件类型、下载读取和制品清理。[现有备份存储](../backend/internal/modules/backup/storage.go#L19)

| 验收场景 | 通过条件 |
|---|---|
| 真实构建与安装 | 从 Jenkins 归档至少一个包，有项目权限的测试人员从平台下载，文件与流水线产出摘要一致，并完成安装 |
| 同 tag 或同 ref 重跑 | 只在 Jenkins 重跑，无需新 Git push。较新的运行先回传、旧运行后回传并重复投递，两次运行仍各自只生成一条记录且取到对应的包 |
| 安装包与镜像同 tag | 模拟旧 Git webhook 先到、制品回传后到。只有安装包作业成功时，候选列表无该版本，直接请求发布也被拒绝。受信服务作业成功后，版本可按现有权限发布 |
| 拒绝越权 | 无项目权限的账号直接访问下载地址也被拒绝，归档路径或文件 ID 无法跨项目取包 |
| 回传校验 | 项目、允许的作业、ref 或检出 SHA 与可信来源不符的事件不能登记有效构建 |
| Jenkins 故障与清理 | 短暂不可达后能重新取包，上游清理后显示制品不可用，原构建历史仍可查 |
| Jenkins 来源变更 | 更新项目作业或替换 Jenkins 实例，遇同构建号仍从原来源取包。原来源不可读时标明不可用 |
| 存量兼容 | 现有发布候选、构建日志和测试槽行为通过回归 |

## P1 Git 与 CI 接入

目前 Git 与 CI 已有独立接口，项目仍由 Git 托管类型推导 CI 引擎，首页就绪度也只检查 Gitea URL。当真实项目需要 Gitea + Jenkins 时，在项目上增加 CI 引擎选择，历史项目默认沿用原映射，新构建记录实际引擎和运行身份。先提供可直接试跑的 Jenkinsfile 和 Gitea Actions 示例，并指出 webhook、凭据、Job 或镜像仓库哪一项阻塞首次构建。若制品试点已被组合限制挡住，将项目级选择提前，接入检查仍可独立交付。[现有引擎映射](../backend/internal/modules/ci/provider.go#L21) · [就绪度检查](../backend/internal/modules/home/module.go#L55)

验收 Gitea + Actions、Gitee + Jenkins 和 Gitea + Jenkins 三条路径。项目更改引擎或作业后，新运行使用新配置，已有明确运行身份的记录继续链接原作业。需要接入下一种 CI 时优先复用带项目鉴权的构建结果入口，用于记录状态和制品。一个仓库有多个组件需要独立交付时，再增加按组件映射流水线的规则。

### 新建项目时按固定模板初始化 Jenkins

**首版范围。** 先用一个 Gitee + Jenkins 的 Compose 服务试点，管理员提供一个已跑通、带版本的固定模板。创建项目时勾选「从模板创建 Jenkins 流水线」，平台保存项目后自动创建一个普通参数化 Pipeline。模板按项目填入 Git 仓库、默认分支、允许的标签规则和项目标识，引用 Jenkins 中已有的构建节点和凭据 ID。作业使用项目 ID 派生的稳定名称，保存 Jenkins 实例、完整作业路径和模板版本，核对后将作业绑定到项目的 `CIJob`。未勾选时可手动绑定已有作业。模板初始化和重试仅由有权限的管理员操作并留审计记录。Jenkins 服务账号的授权范围限于试点作业。复用现有 Jenkins API、平台数据库和后台任务，零新增组件。[项目创建逻辑](../backend/internal/modules/projects/service.go#L107) · [Jenkins Remote Access API](https://www.jenkins.io/doc/book/using/remote-access-api/)

**首次推送。** 复用试点 Jenkins 已安装的 Generic Webhook Trigger，创建作业时把触发器和参数直接写入作业配置，限定仓库身份和允许的 ref。Gitee → Jenkins 是唯一的构建触发路径。默认分支 Push 检出事件中的提交 SHA，`v*` 标签推送传入现有的 `TAG` 参数。Gitee → CustosMachina 的现有 webhook 负责登记版本标签构建。仓库管理员复用已有 webhook，或按项目页指引分别登记，再核对投递。项目页区分作业已绑定和 webhook 待配置或待验证。确认作业可读、触发器生效、绑定成功且两条 webhook 已配置后，用全新作业验收首次推送。默认分支运行在 Jenkins 验证，版本标签还需验证平台状态与日志。[现有 GWT 配置](plan-naming-unification.md#L40) · [Gitee webhook 配置](https://help.gitee.com/webhook/how-to-add-webhook/) · [Generic Webhook Trigger](https://plugins.jenkins.io/generic-webhook-trigger/#plugin-content-pipeline) · [平台标签处理](../backend/internal/modules/ci/service.go#L347)

**失败与重试。** 项目和待初始化请求同时保存到现有数据库。Jenkins 不可达、权限不足或必需配置不匹配时，项目保留并显示原因，管理员修正后可从项目页重试。超时或重启后先用稳定名称查询作业，核对项目归属和必需配置。若 Jenkins 已创建成功，则补做平台绑定。确认作业不存在才重新创建，无法确认时继续标记待核对。同名作业归属或必需配置不符时保留作业并提示冲突。一个项目的并发重试合并到同一初始化请求。

| 验收场景 | 通过条件 |
|---|---|
| 自动创建并绑定 | 勾选后可在项目页看到按指定模板创建的唯一作业、Jenkins 链接和绑定状态，仓库和模板版本与预期一致 |
| 首次推送 | webhook 接入就绪后，第一次推送默认分支只触发目标作业，并检出该次推送的提交，无需先手动跑一次。首次推送 `v*` 标签时，平台能查看该次构建的状态与日志 |
| 触发范围 | 其他仓库或未允许的 ref 不触发试点作业。缺少 webhook 时页面指出待配置项 |
| 失败可恢复 | Jenkins 不可达或拒绝权限时，项目仍可用，原因可查。修正后重试能够完成绑定 |
| 超时、重启和重试 | 模拟 Jenkins 已创建但响应超时、平台重启或重复点击重试，最终只绑定同一个作业。已有异主同名作业保持原配置并显示冲突 |
| 存量兼容 | 手动绑定已有 Jenkins 作业、已有 Gitee + Jenkins 及 Gitea Actions 项目通过回归 |

## P1 服务发布追溯

先选一个仅需固定单个交付镜像的 Compose 服务。受信流水线推送后记录镜像仓库与 digest，绑定本项目的 CI Build ID、检出 SHA 和该提交下的 Compose 文件路径。测试部署开始前便按提交读取部署描述，使用 `image@sha256:…` 拉取镜像，成功后保存此次实际部署的构建和描述版本。试点的正式发布入口按 Build ID 引用同一条已成功部署到测试环境的记录，继续检查项目和正式环境发布权限。试点的新发布也在原 tag 入口执行同一资格校验。[现有测试槽位](../backend/internal/modules/slots/service.go#L370) · [发布门禁](../backend/internal/modules/release/service.go#L247) · [按 digest 拉取镜像](https://docs.docker.com/reference/cli/docker/image/pull/#pull-an-image-by-digest-immutable-identifier)

正式发布保存实际使用的镜像引用及固定的 Compose 来源。回滚按原发布记录读取镜像 digest 和 Compose 提交，记录回滚关联。Registry 按回滚窗口保留对应 digest。历史 tag 发布记录按原有流程回滚，界面注明其回滚依据。平台配置版本用于追溯，配置恢复需独立操作。测试报告、覆盖率和 SBOM 后续按团队需求接入。[现有 Compose 读取与回滚](../backend/internal/modules/release/service.go#L358)

| 验收场景 | 通过条件 |
|---|---|
| 同一构建跨环境 | 测试和正式的实际部署记录指向相同 Build ID、镜像 digest 和 Compose 提交，无需重建镜像 |
| 发布资格 | 安装包构建、失败构建、其他项目的构建，以及同 tag 但未通过测试部署的另一轮运行均被拒绝，直接请求旧 tag 入口也不能绕过校验 |
| tag 变化后的回滚 | 移动 Git tag 并覆盖镜像 tag 后，回滚仍部署原描述和原镜像，发布记录关联至回滚来源 |
| 固定版本缺失 | 镜像 digest 或固定 Compose 描述不可取时，在切流前失败并保留当前入口 |

## P2 外部告警与 k3s 预检

- **外部告警。** 若试点团队已有 Prometheus/Grafana，先接一条 Alertmanager webhook，按来源显式映射项目，保留原始告警链接。复用现有通知路由与事件记录。验收重复投递不会生成重复事件，恢复消息更新对应事件，下一次故障仍可重新通知，并回归 OpenObserve 告警路径。[Alertmanager webhook](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) · [现有告警入口](../backend/internal/modules/observ/handler.go#L76)
- **k3s 预检。** 用真实服务配置校验 Compose 转换范围。在发布前列出被忽略的字段路径，例如 `services.app.volumes`，并预览生成的 K8s 资源。验收有挂载字段的配置能收到明确提示，受支持配置的部署行为通过回归。[转换范围](../backend/internal/modules/k3s/translate.go#L1)

## 交付顺序

先复现 [可靠性专项问题清单](plan-maintenance-reliability.md#二审核基线与问题清单) 中的发布和备份问题，再按当前代码、灰度范围和可用测试环境复估。完成正式蓝绿、灰度和备份各自的验收后可分批发布。选试点和验证 Jenkins 归档可以提前并行。制品开发在真实项目、受信完成事件和最大文件下载路径验证后排期。

每批验收记录代码版本、试点环境、可复跑步骤和结果。制品上线前至少完成一次真实 Jenkins 到设备的取包流程。后续生态项各有启动条件和独立验收，按实际项目的接入顺序排期。发版时将已验证的能力同步到 [当前状态](status.md)。
