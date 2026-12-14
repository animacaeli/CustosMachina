package canary

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"gorm.io/gorm"

	"github.com/custos-machina/backend/internal/modules/notify"
	"github.com/custos-machina/backend/internal/modules/projects"
	"github.com/custos-machina/backend/internal/pkg/logger"
	"github.com/custos-machina/backend/internal/pkg/projlock"
	"github.com/custos-machina/backend/internal/pkg/routeprobe"
	"github.com/custos-machina/backend/internal/pkg/strx"
)

var ErrNotFound = errors.New("策略不存在")

// SSHRunner 灰度承载层需要的最小 SSH 能力（resources.Service 提供实现）。
type SSHRunner interface {
	routeprobe.Remote
}

// ActiveColorGetter 蓝绿活跃色查询（release.Service 提供实现，单向下行依赖：
// canary 不 import release）。返回 "" 表示项目未启用蓝绿（单域存量模式）。
type ActiveColorGetter interface {
	CheckedActiveColor(ctx context.Context, projectID uint) (string, error)
}

type Service struct {
	db     *gorm.DB
	ssh    SSHRunner
	notify *notify.Service
	proj   projects.Reader   // 只读投影，替代 Table("projects") 直读
	colors ActiveColorGetter // 可空：蓝绿活跃色（release.Service 提供；未接入时按单域渲染）

	// mu 串行化策略写操作：流量总和校验与版本推进都是读-改-写，
	// 并发会超 TrafficCap / 出现中间态（单实例部署下进程内锁足够）
	mu sync.Mutex
}

func NewService(db *gorm.DB, ssh SSHRunner, ntfy *notify.Service, proj projects.Reader) *Service {
	return &Service{db: db, ssh: ssh, notify: ntfy, proj: proj}
}

// SetColorGetter 注入蓝绿活跃色查询（release.Service 提供）。
// 事后注入而非构造参数：release.Service 构造依赖本服务（取整份 conf 渲染），
// 构造参数会成环——与 resources.AttachNotifier 同一处理方式。
func (s *Service) SetColorGetter(g ActiveColorGetter) { s.colors = g }

// backendsOf 读取已经提交的两个入口。读取失败时禁止用猜测的容器重写路由。
func (s *Service) backendsOf(ctx context.Context, projectID uint) (backendsConf, error) {
	var out backendsConf
	var bgRow struct {
		ActiveContainer   string
		PromotedContainer string
	}
	if err := s.db.WithContext(ctx).Table("blue_green_states").
		Where("project_id = ?", projectID).Scan(&bgRow).Error; err != nil {
		return out, err
	}
	if bgRow.PromotedContainer != "" {
		out.prodBackend = bgRow.PromotedContainer + ":80"
	} else if bgRow.ActiveContainer != "" {
		out.prodBackend = bgRow.ActiveContainer + ":80"
	}
	var csRow struct{ Container string }
	if err := s.db.WithContext(ctx).Table("canary_states").
		Where("project_id = ?", projectID).Scan(&csRow).Error; err != nil {
		return out, err
	}
	if csRow.Container != "" {
		out.canaryBackend = csRow.Container + ":80"
	}
	return out, nil
}

func (s *Service) FullConf(ctx context.Context, projectID uint, activeColor string) (string, error) {
	cfg, err := s.CandidateConf(ctx, projectID, activeColor, "", "")
	return cfg.Content, err
}

// CandidateConf 仅在本次渲染中替换候选容器，不把未健康的候选写成当前入口。
func (s *Service) CandidateConf(ctx context.Context, projectID uint, activeColor, prod, canary string) (routeprobe.Config, error) {
	current, err := published(s.db.WithContext(ctx), projectID)
	if err != nil {
		return routeprobe.Config{}, err
	}
	if current.Uncertain {
		return routeprobe.Config{}, errors.New("旧版灰度策略无法还原，请先核对并显式发布策略")
	}
	projView, err := s.proj.ViewByID(ctx, projectID)
	if err != nil {
		return routeprobe.Config{}, errors.New("项目不存在")
	}
	backends, err := s.backendsOf(ctx, projectID)
	if err != nil {
		return routeprobe.Config{}, err
	}
	if prod != "" {
		backends.prodBackend = prod + ":80"
	}
	if canary != "" {
		backends.canaryBackend = canary + ":80"
	}
	return renderConfig(strx.NormalizeName(projView.Name), current.Rules, activeColor, backends)
}

// ---- 策略 CRUD ----

type SavePolicyInput struct {
	Type           string `json:"type" binding:"required,oneof=header traffic"`
	HeaderKey      string `json:"headerKey" binding:"omitempty,max=64"`
	HeaderValue    string `json:"headerValue" binding:"omitempty,max=128"`
	TrafficPercent int    `json:"trafficPercent" binding:"omitempty,min=1,max=100"`
	BoundTag       string `json:"boundTag" binding:"required,max=128"`
	Enabled        *bool  `json:"enabled"`
}

func (s *Service) validate(ctx context.Context, projectID uint, in SavePolicyInput, excludeID uint) error {
	projView, err := s.proj.ViewByID(ctx, projectID)
	if err != nil {
		return errors.New("项目不存在")
	}
	switch in.Type {
	case TypeHeader:
		if in.HeaderKey == "" || in.HeaderValue == "" {
			return errors.New("请求头策略需填写 header 键与值")
		}
		if !validHeader(in.HeaderKey) {
			return errors.New("请求头键只能包含字母、数字和连字符，不能使用 Host 或 X-Custos-Probe")
		}
		// 写入 nginx map 片段的值必须限定字符集（Go 转义 ≠ nginx 语法安全）
		for _, ch := range in.HeaderValue {
			if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
				ch == '-' || ch == '_' || ch == '.' || ch >= 0x80) { // 0x80+ 允许中文等 UTF-8 字节
				return errors.New("请求头值只允许字母、数字、-_. 与中文")
			}
		}
	default: // traffic
		if in.TrafficPercent <= 0 {
			return errors.New("流量策略需填写比例")
		}
		if in.Enabled != nil && !*in.Enabled {
			break
		}
		// 总和 ≤ 项目上限（未启用策略与自身不计入）
		var sum int64
		tx := s.db.WithContext(ctx).Model(&Policy{}).
			Where("project_id = ? AND type = ? AND enabled = ?", projectID, TypeTraffic, true)
		if excludeID > 0 {
			tx = tx.Where("id <> ?", excludeID)
		}
		if err := tx.Select("COALESCE(SUM(traffic_percent),0)").Scan(&sum).Error; err != nil {
			return err
		}
		if int(sum)+in.TrafficPercent > projView.TrafficCap {
			return fmt.Errorf("流量比例总和将达 %d%%，超过项目上限 %d%%", int(sum)+in.TrafficPercent, projView.TrafficCap)
		}
	}
	// 绑定标签须是本项目已通过 CI 的 canary 标签
	var cnt int64
	if err := s.db.WithContext(ctx).
		Table("builds").
		Where("project_id = ? AND env_type = ? AND tag = ? AND status = ?", projectID, "canary", in.BoundTag, "success").
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt == 0 {
		return fmt.Errorf("绑定标签 %s 不是本项目已通过 CI 的灰度标签", in.BoundTag)
	}
	return nil
}

func (s *Service) Create(ctx context.Context, projectID uint, in SavePolicyInput) (*Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validate(ctx, projectID, in, 0); err != nil {
		return nil, err
	}
	p := Policy{
		ProjectID: projectID, Type: in.Type,
		HeaderKey: in.HeaderKey, HeaderValue: in.HeaderValue,
		TrafficPercent: in.TrafficPercent, BoundTag: in.BoundTag,
		Enabled: in.Enabled == nil || *in.Enabled,
	}
	if err := s.db.WithContext(ctx).Create(&p).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Service) Update(ctx context.Context, projectID, id uint, in SavePolicyInput) (*Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p Policy
	if err := s.db.WithContext(ctx).Where("project_id = ?", projectID).First(&p, id).Error; err != nil {
		return nil, ErrNotFound
	}
	if err := s.validate(ctx, projectID, in, id); err != nil {
		return nil, err
	}
	p.Type, p.HeaderKey, p.HeaderValue = in.Type, in.HeaderKey, in.HeaderValue
	p.TrafficPercent, p.BoundTag = in.TrafficPercent, in.BoundTag
	if in.Enabled != nil {
		p.Enabled = *in.Enabled
	}
	// 任何修改都回到未发布
	p.PublishedVersion = 0
	if err := s.db.WithContext(ctx).Save(&p).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Service) Delete(ctx context.Context, projectID, id uint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := s.db.WithContext(ctx).Where("project_id = ?", projectID).Delete(&Policy{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// List 项目的策略列表（附当前发布版本号）。
func (s *Service) List(ctx context.Context, projectID uint) ([]Policy, Published, error) {
	var ps []Policy
	if err := s.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id").Find(&ps).Error; err != nil {
		return nil, Published{}, err
	}
	current, err := published(s.db.WithContext(ctx), projectID)
	return ps, current, err
}

// ---- 聚合发布 ----

// Publish 把当前全部启用策略版本化整体生效：渲染 nginx 配置写入灰度部署目标并 reload。
// 版本语义：新版本 = 已发布集合整体替换（旧版本策略全部退回未发布）。
func (s *Service) Publish(ctx context.Context, projectID uint, operator string) (int, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 与蓝绿发布共项目锁：两者都整份重写 <proj>.conf，写入时序必须串行化
	unlock := projlock.Lock(projectID)
	defer unlock()
	db := s.db.WithContext(ctx)
	if err := projlock.Check(db, projectID); err != nil {
		return 0, "", err
	}
	var ps []Policy
	if err := s.db.WithContext(ctx).
		Where("project_id = ? AND enabled = ?", projectID, true).
		Order("id").Find(&ps).Error; err != nil {
		return 0, "", err
	}
	previous, err := published(db, projectID)
	if err != nil {
		return 0, "", err
	}
	if len(ps) == 0 && previous.Version == 0 && !previous.Uncertain {
		return 0, "", errors.New("没有启用的策略可发布")
	}
	// 部署模型只有一个 <proj>-canary 实例：所有策略必须绑定同一灰度标签
	for i := 1; i < len(ps); i++ {
		if ps[i].BoundTag != ps[0].BoundTag {
			return 0, "", fmt.Errorf("策略绑定标签不一致（%s / %s）：一个灰度实例同一时间只跑一个版本", ps[0].BoundTag, ps[i].BoundTag)
		}
	}

	projView, err := s.proj.ViewByID(ctx, projectID)
	if err != nil {
		return 0, "", errors.New("项目不存在")
	}
	projectName := strx.NormalizeName(projView.Name)
	var target struct{ ServerID uint }
	if err := s.db.WithContext(ctx).
		Table("project_env_targets").
		Select("server_id").
		Where("project_id = ? AND env_type = ?", projectID, "canary").
		First(&target).Error; err != nil {
		return 0, "", errors.New("项目未配置灰度环境的部署目标")
	}

	active := ""
	if s.colors != nil {
		active, err = s.colors.CheckedActiveColor(ctx, projectID)
		if err != nil {
			return 0, "", err
		}
	}
	backends, err := s.backendsOf(ctx, projectID)
	if err != nil {
		return 0, "", err
	}
	conf, err := renderConfig(projectName, ps, active, backends)
	if err != nil {
		return 0, "", err
	}
	if conf.Percent > projView.TrafficCap {
		return 0, "", fmt.Errorf("流量比例已超过当前项目上限 %d%%，请先调整策略", projView.TrafficCap)
	}
	activate, err := conf.Prepare(ctx, s.ssh, target.ServerID, projectName)
	if err != nil {
		return 0, "", err
	}
	newV := previous.Version + 1
	change := projlock.Pending{ProjectID: projectID, ServerID: target.ServerID, Operation: "policy", Operator: operator,
		Previous: fmt.Sprint(previous.Version), Candidate: fmt.Sprint(newV)}
	if err := db.Create(&change).Error; err != nil {
		return 0, "", err
	}
	out, err := activate(ctx)
	if err != nil {
		return 0, out, fmt.Errorf("策略切流结果待核对: %w", err)
	}

	if err := change.Complete(db, func(tx *gorm.DB) error {
		if err := tx.Model(&Policy{}).
			Where("project_id = ?", projectID).
			Update("published_version", 0).Error; err != nil {
			return err
		}
		if len(ps) > 0 {
			if err := tx.Model(&Policy{}).Where("id IN ?", policyIDs(ps)).
				Update("published_version", newV).Error; err != nil {
				return err
			}
		}
		for i := range ps {
			ps[i].PublishedVersion = newV
		}
		return tx.Save(&Published{ProjectID: projectID, Version: newV, Rules: ps}).Error
	}); err != nil {
		return 0, "", err
	}
	logger.Infof("[canary] 项目 %d 策略发布 v%d（%d 条），操作人 %s", projectID, newV, len(ps), operator)
	return newV, out, nil
}

func policyIDs(ps []Policy) []uint {
	ids := make([]uint, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	return ids
}
