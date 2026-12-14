package projects

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/custos-machina/backend/internal/pkg/crypto"
	"github.com/custos-machina/backend/internal/pkg/strx"
)

var ErrNotFound = errors.New("项目不存在")

// ProjectOut 对外视图：不含 CI token 密文。
type ProjectOut struct {
	Project
	HasCIToken bool `json:"hasCiToken"`
	Following  bool `json:"following"`
	// Envs 每环境运行概览（环境页/项目列表的"一眼判断"列）：
	// 最近一次发布（tag/状态/时间）+ prod 蓝绿活跃色。两条批量查询，无 N+1。
	Envs         []EnvStatus `json:"envs"`
	RoutePending bool        `json:"routePending"`
}

// EnvStatus 单环境概览。
type EnvStatus struct {
	EnvType         string     `json:"envType"`
	LastTag         string     `json:"lastTag"`
	LastStatus      string     `json:"lastStatus"`
	LastReleaseAt   *time.Time `json:"lastReleaseAt"`
	ActiveTag       string     `json:"activeTag"`
	ActiveReleaseID uint       `json:"activeReleaseId"`
	ActiveColor     string     `json:"activeColor"` // prod 蓝绿活跃色；未启用为空
}

// 密文字段绑定（GCM AAD）
// projects.ci_token 经 crypto.AADProjectCIToken 共享（projects 写 ci 读）

func toOut(p Project) ProjectOut {
	out := ProjectOut{Project: p, HasCIToken: p.CIToken != ""}
	out.CIToken = ""
	out.DeployPrefix = strx.NormalizeName(p.Name) + "-" // 容器视图过滤用（前端不再自行实现命名规则）
	return out
}

type Service struct {
	db     *gorm.DB
	cipher *crypto.Cipher
}

func NewService(db *gorm.DB, cipher *crypto.Cipher) *Service {
	return &Service{db: db, cipher: cipher}
}

type SaveProjectInput struct {
	CreatorID     uint   `json:"-"`
	Name          string `json:"name" binding:"required,max=64"`
	RepoURL       string `json:"repoUrl" binding:"required,url,max=255"`
	RepoPath      string `json:"repoPath" binding:"required,max=255"`
	Provider      string `json:"provider" binding:"omitempty,oneof=gitea gitee"` // 空 = gitea（存量默认）
	CIJob         string `json:"ciJob" binding:"omitempty,max=128"`              // provider=gitee 时的 Jenkins job 名
	CIToken       string `json:"ciToken" binding:"omitempty,max=512"`            // 留空保留
	ComposePath   string `json:"composePath" binding:"omitempty,max=255"`
	DefaultBranch string `json:"defaultBranch" binding:"omitempty,max=128"`
	Remark        string `json:"remark" binding:"omitempty,max=255"` // 备注（Create 覆盖；Update 全量提交语义直接覆盖）
	// 指针语义：Create nil = 不设置（通知群）/默认 true（成功通知）；Update nil = 保留原值
	NotifyProdGroupID   *uint `json:"notifyProdGroupId"`
	NotifyCanaryGroupID *uint `json:"notifyCanaryGroupId"`
	NotifyTestGroupID   *uint `json:"notifyTestGroupId"`
	NotifyOnSuccess     *bool `json:"notifyOnSuccess"`
	TestSlotCount       int   `json:"testSlotCount" binding:"omitempty,min=0,max=64"`
	TrafficCap          int   `json:"trafficCap" binding:"omitempty,min=1,max=100"`
	SlotGraceDays       int   `json:"slotGraceDays" binding:"omitempty,min=1,max=30"`
	// RegistryID 绑定镜像仓库（nil=保留原值；0=解绑）——占位符镜像推导依赖
	RegistryID *uint `json:"registryId"`
}

// validateNotifyGroups 校验环境→群用途匹配：prod/canary 只能绑【P】群，test 只能绑【dev】群。
func (s *Service) validateNotifyGroups(prod, canary, test *uint) error {
	check := func(id *uint, wantScope string) error {
		if id == nil {
			return nil
		}
		var g struct{ Scope string }
		err := s.db.Table("notify_groups").Select("scope").Where("id = ?", *id).First(&g).Error
		if err != nil {
			return fmt.Errorf("通知群 %d 不存在", *id)
		}
		if g.Scope != wantScope {
			return fmt.Errorf("通知群 %d 用途不符（需要 %s 类群）", *id, wantScope)
		}
		return nil
	}
	for _, e := range []struct {
		id    *uint
		scope string
	}{{prod, "prod"}, {canary, "prod"}, {test, "dev"}} {
		if err := check(e.id, e.scope); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Create(ctx context.Context, in SaveProjectInput) (*ProjectOut, error) {
	if err := s.validateNotifyGroups(in.NotifyProdGroupID, in.NotifyCanaryGroupID, in.NotifyTestGroupID); err != nil {
		return nil, err
	}
	onSuccess := true // 默认成功也通知（2026-09-26 用户要求默认勾选）
	if in.NotifyOnSuccess != nil {
		onSuccess = *in.NotifyOnSuccess
	}
	slotCount := defaultInt(in.TestSlotCount, 3)
	p := Project{
		CreatorID: in.CreatorID,
		Name:      in.Name, RepoURL: in.RepoURL, RepoPath: in.RepoPath,
		Provider: defaultStr(in.Provider, "gitea"), CIJob: in.CIJob,
		ComposePath: in.ComposePath, DefaultBranch: defaultStr(in.DefaultBranch, "main"), Remark: in.Remark,
		NotifyProdGroupID:   in.NotifyProdGroupID,
		NotifyCanaryGroupID: in.NotifyProdGroupID, // 灰度通知群恒等于正式（不分离）
		NotifyTestGroupID:   in.NotifyTestGroupID, NotifyOnSuccess: onSuccess,
		TestSlotCount: slotCount, TestSlotPeak: slotCount, // 峰值随创建起步
		TrafficCap:    defaultInt(in.TrafficCap, 50),
		SlotGraceDays: defaultInt(in.SlotGraceDays, 3),
	}
	if in.CIToken != "" {
		enc, err := s.encryptToken(in.CIToken)
		if err != nil {
			return nil, err
		}
		p.CIToken = enc
	}
	if err := s.db.WithContext(ctx).Create(&p).Error; err != nil {
		return nil, err
	}
	out := toOut(p)
	return &out, nil
}

func (s *Service) Update(ctx context.Context, id uint, in SaveProjectInput) (*ProjectOut, error) {
	if err := s.validateNotifyGroups(in.NotifyProdGroupID, in.NotifyCanaryGroupID, in.NotifyTestGroupID); err != nil {
		return nil, err
	}
	var p Project
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&p, id).Error; err != nil {
			return ErrNotFound
		}
		p.Name, p.RepoURL, p.RepoPath = in.Name, in.RepoURL, in.RepoPath
		if in.Provider != "" {
			p.Provider = in.Provider
		}
		p.CIJob = in.CIJob
		p.ComposePath = in.ComposePath
		if in.DefaultBranch != "" {
			p.DefaultBranch = in.DefaultBranch
		}
		p.Remark = in.Remark // 备注全量提交语义（前端两处表单均随整体保存提交）
		// nil = 保留原值（部分更新不清空；显式传 null 会被 JSON 解为 nil，如需清空用前端全量提交约定外的专门接口）
		if in.NotifyProdGroupID != nil {
			p.NotifyProdGroupID = in.NotifyProdGroupID
		}
		// 2026-09-26 用户定案：正式与灰度本质同一生产环境，通知群不分离——灰度恒等于正式
		p.NotifyCanaryGroupID = p.NotifyProdGroupID
		if in.NotifyTestGroupID != nil {
			p.NotifyTestGroupID = in.NotifyTestGroupID
		}
		if in.NotifyOnSuccess != nil {
			p.NotifyOnSuccess = *in.NotifyOnSuccess
		}
		if in.TestSlotCount > 0 {
			p.TestSlotCount = in.TestSlotCount
			p.RemovedSlotDirs = slices.DeleteFunc(p.RemovedSlotDirs, func(slot int) bool {
				return slot <= p.TestSlotCount
			})
			// 峰值只增不减：目录树固化的环境层依据（缩容不回收既有目录）
			if in.TestSlotCount > p.TestSlotPeak {
				p.TestSlotPeak = in.TestSlotCount
			}
		}
		if in.TrafficCap > 0 {
			p.TrafficCap = in.TrafficCap
		}
		if in.SlotGraceDays > 0 {
			p.SlotGraceDays = in.SlotGraceDays
		}
		// RegistryID：nil=保留；非 nil 覆盖（0=解绑）
		if in.RegistryID != nil {
			p.RegistryID = in.RegistryID
		}
		if in.CIToken != "" {
			enc, err := s.encryptToken(in.CIToken)
			if err != nil {
				return err
			}
			p.CIToken = enc
		}
		return tx.Select("*").Omit("id").Updates(&p).Error
	})
	if err != nil {
		return nil, err
	}
	out := toOut(p)
	return &out, nil
}

func (s *Service) Delete(ctx context.Context, id uint) error {
	// 硬删以释放项目名。构建和发布历史继续保留，任务改为平台级通知。
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Unscoped().Delete(&Project{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		for _, table := range []string{"backup_jobs", "cron_jobs"} {
			if err := tx.Table(table).Where("project_id = ?", id).UpdateColumn("project_id", 0).Error; err != nil {
				return err
			}
		}
		return tx.Where("project_id = ?", id).Delete(&EnvTarget{}).Error
	})
}

func (s *Service) List(ctx context.Context) ([]ProjectOut, error) {
	var ps []Project
	if err := s.db.WithContext(ctx).Order("id").Find(&ps).Error; err != nil {
		return nil, err
	}
	out := make([]ProjectOut, len(ps))
	for i, p := range ps {
		out[i] = toOut(p)
	}
	if err := s.fillEnvs(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// 列表和详情共用同一投影。活跃标签只关联已记录的蓝绿切换，不从最近一次发布猜测。
func (s *Service) fillEnvs(ctx context.Context, out []ProjectOut) error {
	if len(out) == 0 {
		return nil
	}
	db := s.db.WithContext(ctx)
	byID := make(map[uint]*ProjectOut, len(out))
	for i := range out {
		byID[out[i].ID] = &out[i]
	}
	latest := db.Table("releases").Select("MAX(id)").Where("deleted_at IS NULL").Group("project_id, env_type")
	pending := db.Table("pending_route_changes")
	if len(out) == 1 {
		latest = latest.Where("project_id = ?", out[0].ID)
		pending = pending.Where("project_id = ?", out[0].ID)
	}
	var rows []struct {
		ProjectID uint
		EnvStatus `gorm:"embedded"`
	}
	if err := db.Table("releases r").
		Select("r.project_id, r.env_type, r.tag AS last_tag, r.status AS last_status, r.created_at AS last_release_at, "+
			"bg.active_color, bg.active_release_id, live.tag AS active_tag").
		Joins("LEFT JOIN blue_green_states bg ON bg.project_id = r.project_id AND r.env_type = 'prod'").
		Joins("LEFT JOIN releases live ON live.id = bg.active_release_id AND live.project_id = r.project_id AND live.env_type = 'prod'").
		Where("r.id IN (?)", latest).Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		if p := byID[row.ProjectID]; p != nil {
			p.Envs = append(p.Envs, row.EnvStatus)
		}
	}
	var ids []uint
	if err := pending.Pluck("project_id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		if p := byID[id]; p != nil {
			p.RoutePending = true
		}
	}
	return nil
}

func (s *Service) Get(ctx context.Context, id uint) (*ProjectOut, []EnvTarget, error) {
	var p Project
	if err := s.db.WithContext(ctx).First(&p, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	var targets []EnvTarget
	if err := s.db.WithContext(ctx).Where("project_id = ?", id).Order("env_type").Find(&targets).Error; err != nil {
		return nil, nil, err
	}
	out := []ProjectOut{toOut(p)}
	if err := s.fillEnvs(ctx, out); err != nil {
		return nil, nil, err
	}
	return &out[0], targets, nil
}

// ---- 环境部署目标 ----

type SaveTargetsInput struct {
	Targets []TargetInput `json:"targets" binding:"required,min=1,dive"`
}

type TargetInput struct {
	EnvType   string `json:"envType" binding:"required,oneof=prod canary test"`
	ServerID  uint   `json:"serverId"` // 0 且 ClusterID=0 = 清空该环境目标（保存整体替换语义）
	Runtime   string `json:"runtime" binding:"omitempty,oneof=compose k3s"`
	ClusterID uint   `json:"clusterId"` // runtime=k3s 时必填（服务层校验）
}

// SaveTargets 整体替换某项目的部署目标（前端表格一次提交）。
func (s *Service) SaveTargets(ctx context.Context, projectID uint, in SaveTargetsInput) error {
	var p Project
	if err := s.db.WithContext(ctx).First(&p, projectID).Error; err != nil {
		return ErrNotFound
	}
	seen := map[string]bool{}
	for _, t := range in.Targets {
		if seen[t.EnvType] {
			return fmt.Errorf("环境 %s 重复配置", t.EnvType)
		}
		seen[t.EnvType] = true
	}
	// 目标行校验（0/0 = 清空该环境，不落行；v0.12.1 复核 N1：校验循环跳过
	// 而事务循环照落 server_id=0 零行，击穿下游 First/Count 守卫并误导排障）
	for _, t := range in.Targets {
		if t.ServerID == 0 && t.ClusterID == 0 {
			continue
		}
		runtime := t.Runtime
		if runtime == "" {
			runtime = RuntimeCompose
		}
		switch runtime {
		case RuntimeK3s:
			// k3s 目标：校验集群存在（server_id 恒 0，不能走 servers 校验）
			var cnt int64
			if err := s.db.Table("k3s_clusters").Where("id = ?", t.ClusterID).Count(&cnt).Error; err != nil {
				return err
			}
			if cnt == 0 {
				return fmt.Errorf("k3s 集群 %d 不存在", t.ClusterID)
			}
		default:
			if t.ServerID == 0 {
				return fmt.Errorf("环境 %s 缺少目标主机", t.EnvType)
			}
			var cnt int64
			if err := s.db.Table("servers").Where("id = ?", t.ServerID).Count(&cnt).Error; err != nil {
				return err
			}
			if cnt == 0 {
				return fmt.Errorf("服务器 %d 不存在", t.ServerID)
			}
		}
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("project_id = ?", projectID).Delete(&EnvTarget{}).Error; err != nil {
			return err
		}
		for _, t := range in.Targets {
			if t.ServerID == 0 && t.ClusterID == 0 {
				continue // 清空：与校验循环对称，绝不落零行
			}
			runtime := t.Runtime
			if runtime == "" {
				runtime = RuntimeCompose
			}
			if err := tx.Create(&EnvTarget{
				ProjectID: projectID, EnvType: t.EnvType, ServerID: t.ServerID, Runtime: runtime, ClusterID: t.ClusterID,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// DecryptedCIToken 项目级 token 解密（M2 gitea 客户端用；空串 = 用全局）。
func (s *Service) DecryptedCIToken(ctx context.Context, projectID uint) (string, error) {
	var p Project
	if err := s.db.WithContext(ctx).First(&p, projectID).Error; err != nil {
		return "", ErrNotFound
	}
	if p.CIToken == "" {
		return "", nil
	}
	if s.cipher == nil {
		return "", errors.New("平台主密钥未配置")
	}
	return s.cipher.Decrypt(p.CIToken, crypto.AADProjectCIToken)
}

func (s *Service) encryptToken(token string) (string, error) {
	if s.cipher == nil {
		return "", errors.New("平台主密钥未配置，无法加密 CI token")
	}
	return s.cipher.Encrypt(token, crypto.AADProjectCIToken)
}

func defaultStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func defaultInt(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
