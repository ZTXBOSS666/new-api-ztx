package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/clause"
)

func TestLegacyRefundCleanup(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := useSystemTaskMatrixDB(t, dialect)
			require.NoError(t, db.AutoMigrate(&SystemTaskLock{}))
			t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(&SystemTaskLock{})) })
			const (
				configs = "history_test_log_refund_configs"
				runs    = "history_test_log_refund_runs"
				records = "history_test_log_refund_records"
			)
			legacy := []string{configs, runs, records}
			for _, table := range legacy {
				require.False(t, db.Migrator().HasTable(table))
			}
			for range 2 {
				require.NoError(t, cleanupLegacyRefunds(db), "fresh database")
			}

			// Mirror the old ZTX tables in the test namespace only. Keep type and
			// task IDs distinct from similarly named tasks that must survive.
			create := func(table, columns string) {
				t.Helper()
				require.NoError(t, db.Exec("CREATE TABLE ? (id bigint PRIMARY KEY, "+columns+")", clause.Table{Name: table}).Error)
				t.Cleanup(func() { require.NoError(t, db.Exec("DROP TABLE IF EXISTS ?", clause.Table{Name: table}).Error) })
			}
			create(configs, "enabled boolean, updated_at bigint")
			create(records, "log_id bigint UNIQUE, user_id bigint, refund_date varchar(10), quota bigint, created_at bigint")
			create(runs, "target_date varchar(10), unexpected_column int")
			require.NoError(t, db.Table(records).Create(map[string]any{"id": 1, "log_id": 21, "user_id": 17, "quota": 35}).Error)
			kept := []string{"history_test_users", "history_test_logs", "history_test_lottery_entries", "history_test_top_ups"}
			for _, name := range kept {
				create(name, "quota bigint UNIQUE")
				require.NoError(t, db.Table(name).Create(map[string]any{"id": 17, "quota": 12345}).Error)
			}
			tasks := []SystemTask{
				{TaskID: "old-a", Type: "log_refund", Status: SystemTaskStatusSucceeded},
				{TaskID: "old-b", Type: "log_refund", Status: SystemTaskStatusFailed},
				{TaskID: "lottery", Type: SystemTaskTypeLotterySettlement, Status: SystemTaskStatusRunning},
				{TaskID: "other", Type: "log_refund_other", Status: SystemTaskStatusSucceeded},
				{TaskID: "case", Type: "LOG_REFUND", Status: SystemTaskStatusSucceeded},
			}
			require.NoError(t, db.Create(&tasks).Error)
			require.ErrorContains(t, cleanupLegacyRefunds(db), "unexpected schema")
			require.True(t, db.Migrator().HasTable(configs))
			require.NoError(t, db.Exec("DROP TABLE ?", clause.Table{Name: runs}).Error)
			require.NoError(t, db.Exec("CREATE TABLE ? (id bigint PRIMARY KEY, target_date varchar(10), ? varchar(16), log_count bigint, user_count bigint, refunded_quota bigint, failed_count bigint, truncated boolean, created_at bigint)", clause.Table{Name: runs}, clause.Column{Name: "trigger"}).Error)

			for _, status := range []SystemTaskStatus{SystemTaskStatusPending, SystemTaskStatusRunning} {
				require.NoError(t, db.Model(&tasks[0]).Update("status", status).Error)
				require.ErrorContains(t, cleanupLegacyRefunds(db), "unfinished")
			}
			require.NoError(t, db.Model(&tasks[0]).Update("status", SystemTaskStatusSucceeded).Error)
			lease := SystemTaskLock{Type: "log_refund", TaskID: "old-a", LockedUntil: common.GetTimestamp() + 600}
			require.NoError(t, db.Create(&lease).Error)
			require.ErrorContains(t, cleanupLegacyRefunds(db), "lease is active")
			var count int64
			require.NoError(t, db.Table(records).Count(&count).Error)
			require.EqualValues(t, 1, count)
			require.NoError(t, db.Model(&SystemTask{}).Count(&count).Error)
			require.EqualValues(t, 5, count)
			require.NoError(t, db.Delete(&lease).Error)

			for range 2 {
				require.NoError(t, cleanupLegacyRefunds(db))
				for _, table := range legacy {
					require.False(t, db.Migrator().HasTable(table), table)
				}
				var ids []string
				require.NoError(t, db.Model(&SystemTask{}).Order("task_id").Pluck("task_id", &ids).Error)
				require.Equal(t, []string{"case", "lottery", "other"}, ids)
				for _, name := range kept {
					require.NoError(t, db.Table(name).Where("id = ? AND quota = ?", 17, 12345).Count(&count).Error)
					require.EqualValues(t, 1, count, name)
				}
			}
			require.Error(t, db.Create(&SystemTask{TaskID: "lottery", Type: "other"}).Error, "task ID must remain unique")
			// A MySQL process can stop after the DDL commits but before the DELETE.
			require.NoError(t, db.Create(&SystemTask{TaskID: "leftover", Type: "log_refund", Status: SystemTaskStatusFailed}).Error)
			require.NoError(t, cleanupLegacyRefunds(db))
			require.NoError(t, db.Model(&SystemTask{}).Count(&count).Error)
			require.EqualValues(t, 3, count)
		})
	}
}
