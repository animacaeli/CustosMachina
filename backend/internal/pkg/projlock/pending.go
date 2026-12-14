package projlock

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// Pending 是跨重启的路由变更记录。调用方须持有 Lock(ProjectID)。
// 在可能切换入口的第一条远端指令之前单独提交，不能和远端操作放在一个事务内。
type Pending struct {
	ProjectID uint `gorm:"primaryKey;autoIncrement:false"`
	ServerID  uint
	ReleaseID uint
	Operation string `gorm:"size:32;not null"`
	Phase     string `gorm:"size:32;not null;default:nginx"`
	Previous  string `gorm:"size:255"`
	Candidate string `gorm:"size:255"`
	Operator  string `gorm:"size:128"`
	CreatedAt time.Time
}

func (Pending) TableName() string { return "pending_route_changes" }

func Check(db *gorm.DB, projectID uint) error {
	var changes []Pending
	if err := db.Where("project_id = ?", projectID).Limit(1).Find(&changes).Error; err != nil {
		return fmt.Errorf("无法核对项目路由状态: %w", err)
	}
	if len(changes) > 0 {
		p := changes[0]
		return fmt.Errorf("项目 %d 的 %s 路由待核对（主机 %d，发布 #%d），请联系管理员核对实际入口", projectID, p.Operation, p.ServerID, p.ReleaseID)
	}
	return nil
}

// Complete 只在远端操作明确成功后调用。写状态与解除保护必须同时成功。
func (p *Pending) Complete(db *gorm.DB, persist func(*gorm.DB) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := persist(tx); err != nil {
			return err
		}
		result := tx.Where("project_id = ? AND operation = ? AND release_id = ?", p.ProjectID, p.Operation, p.ReleaseID).
			Delete(&Pending{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("待核对记录已变化")
		}
		return nil
	})
}
