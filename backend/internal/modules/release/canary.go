package release

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/custos-machina/backend/internal/pkg/projlock"
	"github.com/custos-machina/backend/internal/pkg/strx"
)

// 调用方持有项目锁，候选域经健康检查及配置切换后才可取代旧灰度域。
func (s *Service) deployCanary(ctx context.Context, p *projectRow, rel *Release, yamlContent, image string) (string, error) {
	if s.canary == nil {
		return "", errors.New("未装配灰度配置渲染器")
	}
	db := s.db.WithContext(ctx)
	var old CanaryState
	if err := db.First(&old, "project_id = ?", rel.ProjectID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	active, err := s.CheckedActiveColor(ctx, rel.ProjectID)
	if err != nil {
		return "", err
	}
	project := strx.NormalizeName(p.Name)
	domain := project + "-" + strx.NormalizeName(rel.Tag)
	if !strings.HasPrefix(domain, project+"-canary-") ||
		(old.Domain != "" && old.Domain != project+"-canary" && !strings.HasPrefix(old.Domain, project+"-canary-")) {
		return "", errors.New("灰度域名与当前项目或标签不符，请先核对")
	}
	if domain == old.Domain || strings.HasPrefix(old.Container, domain+"-") {
		return "", errors.New("候选域可能正在承载流量，请使用新的灰度标签")
	}
	out, _, container, err := s.res.DeployComposeToImageEnv(ctx, rel.ServerID, domain, yamlContent, image, "prod")
	if err != nil {
		return out, err
	}
	if container == "" {
		container = domain + "-server-1"
	}
	beforeSwitch := func(cause error) (string, error) {
		if _, cleanup := s.res.DestroyCompose(ctx, rel.ServerID, domain); cleanup != nil {
			cause = errors.Join(cause, fmt.Errorf("清理候选 %s 失败: %w", domain, cleanup))
		}
		return out, cause
	}
	if err := s.res.WaitComposeHealthy(ctx, rel.ServerID, domain, healthGateTimeout); err != nil {
		return beforeSwitch(fmt.Errorf("灰度健康检查失败: %w", err))
	}
	conf, err := s.canary.CandidateConf(ctx, rel.ProjectID, active, "", container)
	if err != nil {
		return beforeSwitch(err)
	}
	activate, err := conf.Prepare(ctx, s.res, rel.ServerID, project)
	if err != nil {
		return beforeSwitch(err)
	}
	change := projlock.Pending{ProjectID: rel.ProjectID, ServerID: rel.ServerID, ReleaseID: rel.ID,
		Operation: "canary", Previous: old.Domain, Candidate: domain, Operator: rel.ReleaseBy}
	if err := db.Create(&change).Error; err != nil {
		return beforeSwitch(err)
	}
	if _, err := activate(ctx); err != nil {
		return out, fmt.Errorf("灰度切流结果待核对，保留新旧域并阻断后续变更: %w", err)
	}
	next := CanaryState{ProjectID: rel.ProjectID, Domain: domain, Container: container}
	if err := change.Complete(db, func(tx *gorm.DB) error { return tx.Save(&next).Error }); err != nil {
		return out, fmt.Errorf("灰度状态写入失败，保留新旧域，入口待核对: %w", err)
	}
	if old.Domain != "" {
		if _, err := s.res.DestroyCompose(ctx, rel.ServerID, old.Domain); err != nil {
			out += fmt.Sprintf("\n旧灰度域 %s 清理失败: %v", old.Domain, err)
		}
	}
	return out, nil
}
