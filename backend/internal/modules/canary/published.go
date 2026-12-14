package canary

import (
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Published 保存最后一次实际生效的整组策略。草稿改名、禁用、删除都不影响它。
// Version 在发布空集合（撤销分流）后也保留。
type Published struct {
	ProjectID uint     `gorm:"primaryKey;autoIncrement:false"`
	Version   int      `gorm:"not null"`
	Rules     []Policy `gorm:"serializer:json;type:text"`
	Uncertain bool     `gorm:"not null"`
}

func (Published) TableName() string { return "canary_published_sets" }

func published(db *gorm.DB, projectID uint) (Published, error) {
	var current Published
	err := db.Where("project_id = ?", projectID).Take(&current).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Published{ProjectID: projectID}, nil
	}
	return current, err
}

// MigratePublished 旧库只在策略行保留版本。改写或软删除后无法还原旧规则时，
// 由管理员核对并显式发布，不能在应用发版时猜测或清空实际分流。
func MigratePublished(db *gorm.DB) error {
	if err := db.AutoMigrate(&Published{}); err != nil {
		return err
	}
	if !db.Migrator().HasTable(&Policy{}) {
		return nil
	}
	var policies []Policy
	if err := db.Unscoped().Order("id").Find(&policies).Error; err != nil {
		return err
	}
	sets := make(map[uint]*Published)
	for _, p := range policies {
		s := sets[p.ProjectID]
		if s == nil {
			s = &Published{ProjectID: p.ProjectID}
			sets[p.ProjectID] = s
		}
		if p.PublishedVersion == 0 {
			if p.UpdatedAt.After(p.CreatedAt) {
				s.Uncertain = true
			}
			continue
		}
		if p.DeletedAt.Valid || !p.Enabled || (s.Version != 0 && s.Version != p.PublishedVersion) {
			s.Uncertain = true
		}
		s.Version = max(s.Version, p.PublishedVersion)
		s.Rules = append(s.Rules, p)
	}
	for _, s := range sets {
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(s).Error; err != nil {
			return err
		}
	}
	return nil
}
