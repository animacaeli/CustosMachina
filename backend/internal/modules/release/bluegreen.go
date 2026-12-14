// Compose 蓝绿发布。候选只参与本次渲染，发出切流指令后不能凭通信错误判断流量归属。
package release

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"gorm.io/gorm"

	"github.com/custos-machina/backend/internal/pkg/jobs"
	"github.com/custos-machina/backend/internal/pkg/logger"
	"github.com/custos-machina/backend/internal/pkg/projlock"
	"github.com/custos-machina/backend/internal/pkg/routeprobe"
	"github.com/custos-machina/backend/internal/pkg/strx"
)

const (
	ColorBlue  = "blue"
	ColorGreen = "green"

	// healthGateTimeout 健康门禁超时：compose healthcheck 的 interval×retries
	// 通常 30~60s，3 分钟足够覆盖慢启动服务
	healthGateTimeout = 3 * time.Minute
)

// drainWindowDefault 存量连接在旧颜色上跑完的默认窗口（可被 ReleaseInput.
// DrainSecs 覆盖；长连接服务依赖客户端重连，见接入规范）。
var drainWindowDefault = 30 * time.Second

// hasHealthcheck 静态前置检查：compose 里是否至少一个服务定义了 healthcheck
// （没有时健康门禁只能判 running——起得来就算过，提前告知而非等 3 分钟超时）。
func hasHealthcheck(yamlContent string) bool {
	var doc struct {
		Services map[string]struct {
			Healthcheck map[string]any `yaml:"healthcheck"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(yamlContent), &doc); err != nil {
		return false
	}
	for _, svc := range doc.Services {
		if len(svc.Healthcheck) > 0 {
			return true
		}
	}
	return false
}

// deployer 蓝绿链路需要的部署能力（*resources.Service 实现；接口化便于测试）。
type Deployer interface {
	DeployComposeTo(ctx context.Context, serverID uint, name, yamlContent string) (string, string, error)
	DeployComposeToImage(ctx context.Context, serverID uint, name, yamlContent, image string) (string, string, string, error)
	// v0.14.1：{env} 挂载段渲染版（蓝绿恒 prod；mock 实现转发旧方法即可）
	DeployComposeToImageEnv(ctx context.Context, serverID uint, name, yamlContent, image, envSeg string) (string, string, string, error)
	WaitComposeHealthy(ctx context.Context, serverID uint, name string, timeout time.Duration) error
	routeprobe.Remote
	DestroyCompose(ctx context.Context, serverID uint, name string) (string, error)
	RenameContainer(ctx context.Context, serverID uint, oldName, newName string) error
	RegistryLogin(ctx context.Context, serverID uint, registryAddr, username, password string) error
	RegistryLogout(ctx context.Context, serverID uint, registryAddr string)
}

// confRenderer 整份 nginx conf 单写者（*canary.Service 实现）。
type ConfRenderer interface {
	FullConf(ctx context.Context, projectID uint, activeColor string) (string, error)
	CandidateConf(ctx context.Context, projectID uint, activeColor, prod, canary string) (routeprobe.Config, error)
}

// ActiveColor 仅供只读展示，路由写操作使用 CheckedActiveColor。
func (s *Service) ActiveColor(ctx context.Context, projectID uint) string {
	c, err := s.CheckedActiveColor(ctx, projectID)
	if err != nil {
		logger.Warnf("[release] 查询项目 %d 蓝绿状态失败（按未启用处理）: %v", projectID, err)
		return ""
	}
	return c
}

// CheckedActiveColor 严格版：DB 错误显式报错（发布链路用，错判"首次"
// 会对正在承载流量的活跃域原地重建 = 停机）。
func (s *Service) CheckedActiveColor(ctx context.Context, projectID uint) (string, error) {
	var st BGState
	err := s.db.WithContext(ctx).First(&st, "project_id = ?", projectID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil // 未启用蓝绿
	}
	if err != nil {
		return "", fmt.Errorf("查询蓝绿状态失败: %w", err)
	}
	if st.ActiveColor != ColorBlue && st.ActiveColor != ColorGreen {
		return "", errors.New("蓝绿状态异常，请核对实际入口")
	}
	if st.ActiveContainer == "" && st.PromotedContainer == "" {
		return "", errors.New("历史蓝绿记录缺少活跃容器，请核对主机入口并补齐记录")
	}
	if i := strings.LastIndex(st.ActiveContainer, "-prod-"); i >= 0 && strings.HasPrefix(st.ActiveContainer[i:], "-prod-"+oppositeColor(st.ActiveColor)+"-") {
		return "", errors.New("活跃容器与颜色记录不一致，请先核对实际入口")
	}
	return st.ActiveColor, nil
}

// ActiveDomainFor 实现 cron.DomainResolver：项目基础名 → 当前活跃的隔离域名。
// 启用蓝绿的项目返回 <norm>-prod-<活跃色>（任务与业务同版本同网络）；未启用/
// 项目不存在/查询错误返回规范化后的名称（兜底分支不得原样回吐用户输入——
// 该值会拼进目标机 shell 命令，v0.12.0 审计严重项 2 的注入面之一）。
// 事后注入而非构造参数（app 层 SetDomainResolver），避免 cron↔release 构造环。
func (s *Service) ActiveDomainFor(ctx context.Context, baseName string) string {
	norm := strx.NormalizeName(baseName)
	var pid uint
	if err := s.db.WithContext(ctx).Table("projects").
		Select("id").Where("name IN ?", []string{baseName, norm}).
		Scan(&pid).Error; err != nil || pid == 0 {
		return norm
	}
	var st BGState
	if err := s.db.WithContext(ctx).
		First(&st, "project_id = ?", pid).Error; err != nil {
		return norm
	}
	if st.ActiveColor != ColorBlue && st.ActiveColor != ColorGreen {
		return norm
	}
	logger.Infof("[release] 定时任务域名解析：%s → %s-prod-%s（跟随蓝绿活跃色）", baseName, norm, st.ActiveColor)
	return fmt.Sprintf("%s-prod-%s", norm, st.ActiveColor)
}

func oppositeColor(c string) string {
	if c == ColorBlue {
		return ColorGreen
	}
	return ColorBlue // 无状态（首次）从 blue 起
}

func (s *Service) colorDomain(projName, color string) string {
	return fmt.Sprintf("%s-prod-%s", projName, color)
}

// startBlueGreen 蓝绿发布入口（任务化）：同步建一条 running 记录后立即返回，
// 主链路后台执行、阶段日志增量刷库——前端轮询 GET /releases/:id 看进度，
// 管理员关浏览器不影响执行（ctx 已 WithoutCancel）。
func (s *Service) startBlueGreen(ctx context.Context, p *projectRow, target *EnvTargetRow, in ReleaseInput, operator, yamlContent string, reg *registryCred, rollbackOf ...uint) (*Release, error) {
	if s.canary == nil {
		return nil, errors.New("蓝绿发布依赖的配置渲染器未装配")
	}
	rel := Release{
		ProjectID: in.ProjectID, EnvType: in.EnvType, Tag: in.Tag,
		ServerID: target.ServerID, Runtime: "compose",
		ReleaseBy: operator, Status: ReleaseRunning, RollbackOf: rollbackOfRef(rollbackOf),
		Output: time.Now().Format("15:04:05") + " 发布已受理，后台执行中…",
	}
	if err := s.db.WithContext(ctx).Create(&rel).Error; err != nil {
		return nil, err
	}
	work := rel
	jobs.GoSafe("release:bluegreen", func() {
		s.executeBlueGreen(context.WithoutCancel(ctx), p, target, in, &work, yamlContent, reg)
	})
	return &rel, nil
}

// 发送切流指令之前的门禁失败才允许清理候选域。
// 全程项目级互斥（与 canary.Publish 共锁）：conf 的写入时序必须串行化，
// 否则双发布/发布与灰度交错会互相销毁对方刚切好的域或写坏 conf。
func (s *Service) executeBlueGreen(ctx context.Context, p *projectRow, target *EnvTargetRow, in ReleaseInput, rel *Release, yamlContent string, reg *registryCred) {
	unlock := projlock.Lock(in.ProjectID)
	defer unlock()

	db := s.db.WithContext(ctx)
	norm := strx.NormalizeName(p.Name)
	drain := drainWindowDefault
	if in.DrainSecs > 0 {
		drain = time.Duration(in.DrainSecs) * time.Second
	}
	startedAt := time.Now()
	var steps []string
	step := func(format string, args ...any) {
		steps = append(steps, time.Now().Format("15:04:05")+" "+fmt.Sprintf(format, args...))
		// 阶段性刷库：前端轮询近实时看到发布进行到哪一步
		s.db.Model(&Release{}).Where("id = ?", rel.ID).
			Update("output", truncate(strings.Join(steps, "\n"), 8000))
	}
	// record 收尾：更新记录 + 通知（conf 切换后的失败也必须留痕，不能吞）
	record := func(status string) {
		rel.Status = status
		rel.DurationSecs = int(time.Since(startedAt).Seconds())
		rel.Output = truncate(strings.Join(steps, "\n"), 8000)
		if err := s.db.Model(&Release{}).Where("id = ?", rel.ID).Updates(map[string]any{
			"status": status, "duration_secs": rel.DurationSecs, "output": rel.Output,
		}).Error; err != nil {
			logger.Errorf("[release] 项目 %d 发布记录更新失败: %v", in.ProjectID, err)
		}
		s.notifyRelease(ctx, p, rel)
	}
	abort := func(err error) {
		step("停止发布: %v", err)
		record(ReleaseFailed)
	}
	if err := projlock.Check(db, in.ProjectID); err != nil {
		abort(err)
		return
	}
	if err := s.recheckTarget(ctx, in, target); err != nil {
		abort(err)
		return
	}
	// 受理时可能排在另一次切流之后，拿到项目锁才可选色。
	oldColor, err := s.CheckedActiveColor(ctx, in.ProjectID)
	if err != nil {
		abort(err)
		return
	}
	newColor := oppositeColor(oldColor)
	rel.Color = newColor
	result := db.Model(&Release{}).Where("id = ?", rel.ID).Update("color", newColor)
	if result.Error != nil || result.RowsAffected != 1 {
		abort(fmt.Errorf("记录候选颜色失败: %v", result.Error))
		return
	}
	newDomain := s.colorDomain(norm, newColor)
	if reg != nil && reg.HasCred {
		if err := s.res.RegistryLogin(ctx, target.ServerID, strings.SplitN(reg.Address, "/", 2)[0], reg.Username, reg.Password); err != nil {
			abort(fmt.Errorf("目标机 registry 登录失败: %w", err))
			return
		}
		defer s.res.RegistryLogout(context.WithoutCancel(ctx), target.ServerID, reg.Address)
	}
	fail := func(err error) {
		// 仅在 conf 尚未切换到新域时才可安全销毁新域
		if out, derr := s.res.DestroyCompose(ctx, target.ServerID, newDomain); derr != nil {
			step("销毁新颜色域失败（可手动清理 %s）: %v\n%s", newDomain, derr, out)
		} else {
			step("已销毁未通过门禁的新颜色域 %s", newDomain)
		}
		step("发布失败: %v", err)
		record(ReleaseFailed)
	}

	// 0. 前置检查：compose 无任何 healthcheck 时门禁只能判 running（起得来
	// 就算过）——提前说明而非让人等 3 分钟超时才发现配置缺失
	if !hasHealthcheck(yamlContent) {
		step("警告：compose 未定义任何 healthcheck，健康门禁将只校验容器 running（建议为入口服务补 healthcheck）")
	}

	// 1. 部署新颜色域（先起容器再写 conf：upstream 引用的容器名必须已可解析）；
	// {env} 挂载段恒 prod（蓝绿是 prod 环境形态，与 canary 同源 prod 配置）
	step("部署新颜色域 %s（标签 %s）", newDomain, in.Tag)
	out, _, activeContainer, err := s.res.DeployComposeToImageEnv(ctx, target.ServerID, newDomain, yamlContent,
		reg.imageFor(p.Name, in.Tag), "prod")
	if err != nil {
		step("部署输出:\n%s", out)
		fail(fmt.Errorf("新颜色域部署失败: %w", err))
		return
	}

	// 2. 健康门禁：全部服务 running 且（有 healthcheck 的）healthy 才继续
	step("健康门禁：等待 %s 全部服务就绪（最长 %s）", newDomain, healthGateTimeout)
	if err := s.res.WaitComposeHealthy(ctx, target.ServerID, newDomain, healthGateTimeout); err != nil {
		fail(fmt.Errorf("健康门禁未通过: %w", err))
		return
	}

	// 3. 已通过门禁的候选只传给渲染器。旧状态保留到远端确认成功。
	if activeContainer == "" {
		activeContainer = newDomain + "-server-1"
	}
	conf, err := s.canary.CandidateConf(ctx, in.ProjectID, newColor, activeContainer, "")
	if err != nil {
		fail(fmt.Errorf("渲染 nginx 配置失败: %w", err))
		return
	}
	activate, err := conf.Prepare(ctx, s.res, target.ServerID, norm)
	if err != nil {
		fail(err)
		return
	}
	suffix := ""
	if oldColor != "" {
		suffix = "-" + oldColor
	}
	change := projlock.Pending{ProjectID: in.ProjectID, ServerID: target.ServerID,
		ReleaseID: rel.ID, Operation: "prod", Previous: norm + "-prod" + suffix, Candidate: activeContainer, Operator: rel.ReleaseBy}
	if err := db.Create(&change).Error; err != nil {
		fail(fmt.Errorf("写入待核对记录失败，未发送切流指令: %w", err))
		return
	}
	step("切换 nginx conf → %s（主机 %d，候选 %s）", newColor, target.ServerID, activeContainer)
	out, err = activate(ctx)
	if err != nil {
		abort(fmt.Errorf("nginx 切换结果待核对，保留新旧域并阻断后续变更: %w\n%s", err, out))
		return
	}
	step("业务入口探测通过，核对到预期容器")
	state := BGState{ProjectID: in.ProjectID, ActiveColor: newColor, ActiveContainer: activeContainer,
		ActiveReleaseID: rel.ID}
	if err := change.Complete(db, func(tx *gorm.DB) error {
		return tx.Save(&state).Error
	}); err != nil {
		abort(fmt.Errorf("蓝绿状态落库失败，候选域 %s 保留运行，入口待核对: %w", newDomain, err))
		return
	}

	// 4. drain 窗口：存量连接在旧颜色上跑完（长连接由客户端重连兜底）
	if oldColor != "" {
		step("drain %s：存量连接跑完（%s）", oldColor, drain)
		time.Sleep(drain)
		// 5. 销毁旧颜色域
		oldDomain := s.colorDomain(norm, oldColor)
		if out, err := s.res.DestroyCompose(ctx, target.ServerID, oldDomain); err != nil {
			step("警告：旧颜色域 %s 销毁失败（不影响流量，可手动清理）: %v\n%s", oldDomain, err, out)
		} else {
			step("已销毁旧颜色域 %s", oldDomain)
		}
	} else {
		// 首次蓝绿：存量单域 <proj>-prod 不自动销毁（无法确认是否为他用），提示手动下线
		step("首次蓝绿：原单域 %s-prod 已不承载流量，确认后可手动下线", norm)
	}

	record(ReleaseSuccess)
}
