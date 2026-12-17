package model

import (
	"fmt"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The old tables and task rows are the migration's only state. An empty
// installation or a completed upgrade needs no writes or options marker.
// All old workers must be stopped before upgrading: MySQL DDL commits implicitly.
func cleanupLegacyRefunds(db *gorm.DB) error {
	const taskType = "log_refund"
	var tasks []SystemTask
	if err := db.Select("id", "type", "status").Where("type = ?", taskType).Find(&tasks).Error; err != nil {
		return err
	}
	var ids []int64
	for _, task := range tasks {
		// MySQL may match other spellings under a case-insensitive collation.
		if task.Type != taskType {
			continue
		}
		if task.Status != SystemTaskStatusSucceeded && task.Status != SystemTaskStatusFailed {
			return fmt.Errorf("legacy refund task %d is unfinished; resolve it before upgrading", task.ID)
		}
		ids = append(ids, task.ID)
	}

	tables, err := db.Migrator().GetTables()
	if err != nil {
		return err
	}
	var retired []string
	for _, legacy := range []struct {
		model   string
		columns []string
	}{
		{"LogRefundConfig", []string{"id", "enabled", "updated_at"}},
		{"LogRefundRun", []string{"id", "target_date", "trigger", "log_count", "user_count", "refunded_quota", "failed_count", "created_at"}},
		{"LogRefundRecord", []string{"id", "log_id", "user_id", "refund_date", "quota", "created_at"}},
	} {
		name := db.NamingStrategy.TableName(legacy.model)
		if !slices.Contains(tables, name) {
			continue
		}
		// Check every table before removing any. Older runs predate truncated.
		fields, err := db.Migrator().ColumnTypes(name)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", name, err)
		}
		columns := make([]string, len(fields))
		for i, field := range fields {
			columns[i] = field.Name()
		}
		if legacy.model == "LogRefundRun" && slices.Contains(columns, "truncated") {
			legacy.columns = append(legacy.columns, "truncated")
		}
		slices.Sort(columns)
		slices.Sort(legacy.columns)
		if !slices.Equal(columns, legacy.columns) {
			return fmt.Errorf("unexpected schema for %s; refusing to delete legacy refund data", name)
		}
		retired = append(retired, name)
	}
	if len(retired) == 0 && len(ids) == 0 {
		return nil
	}
	var active int64
	if err := db.Model(&SystemTaskLock{}).Where("type = ? AND locked_until >= ?", taskType, common.GetTimestamp()).Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return fmt.Errorf("legacy refund worker lease is active; stop old workers and wait for expiry before upgrading")
	}

	// Do not use Migrator.DropTable: some drivers add CASCADE or disable
	// foreign keys. Leave the deduplication ledger until the last drop.
	for _, name := range retired {
		if err := db.Exec("DROP TABLE IF EXISTS ?", clause.Table{Name: name}).Error; err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
	}
	for batch := range slices.Chunk(ids, 500) {
		if err := db.Where("type = ? AND id IN ? AND status IN ?", taskType, batch,
			[]SystemTaskStatus{SystemTaskStatusSucceeded, SystemTaskStatusFailed}).Delete(&SystemTask{}).Error; err != nil {
			return err
		}
	}
	return nil
}
