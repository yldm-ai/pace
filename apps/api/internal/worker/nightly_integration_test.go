package worker

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// nightlyAgainstSchema is the nightly tasks inside a transaction that is rolled back when the test ends.
func nightlyAgainstSchema(t *testing.T, now time.Time) (*NightlyTasks, *gorm.DB) {
	t.Helper()
	databaseURL := os.Getenv("WORKER_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set WORKER_TEST_DATABASE_URL to a disposable database with the migrated schema")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	database, err := gorm.Open(postgres.Open(databaseURL), &gorm.Config{})
	if err != nil {
		t.Fatalf("open integration database: %v", err)
	}
	sqlDatabase, err := database.DB()
	if err != nil {
		t.Fatalf("access integration database: %v", err)
	}
	t.Cleanup(func() { _ = sqlDatabase.Close() })
	transaction := database.WithContext(ctx).Begin()
	if transaction.Error != nil {
		t.Fatalf("begin integration transaction: %v", transaction.Error)
	}
	t.Cleanup(func() { _ = transaction.Rollback().Error })

	tasks := NewNightlyTasks(transaction, nil, nil, slog.New(slog.DiscardHandler))
	tasks.clock = func() time.Time { return now }
	return tasks, transaction
}

// The sweep has to name the table the migrations create, and take the link and nothing else from the rows that are due.
func TestTheExportLinkSweepAgainstTheSchema(t *testing.T) {
	now := time.Date(2026, time.September, 15, 1, 30, 0, 0, time.UTC)
	tasks, transaction := nightlyAgainstSchema(t, now)

	identifier := func() string {
		value, err := newTaskUUID()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	insert := func(table string, row map[string]any) {
		t.Helper()
		if err := transaction.Table(table).Create(row).Error; err != nil {
			t.Fatalf("insert into %s: %v", table, err)
		}
	}
	userID, workspaceID := identifier(), identifier()
	insert("users", map[string]any{
		"id": userID, "username": userID, "password": "!", "display_name": "sweep", "first_name": "", "last_name": "",
		"avatar": "", "token": "", "user_timezone": "UTC", "last_location": "", "created_location": "",
		"last_login_ip": "", "last_logout_ip": "", "last_login_medium": "email", "last_login_uagent": "",
		"date_joined": now, "created_at": now, "updated_at": now,
		"is_active": true, "is_bot": false, "is_email_valid": false, "is_email_verified": false, "is_managed": false,
		"is_password_autoset": true, "is_password_expired": false, "is_password_reset_required": false,
		"is_staff": false, "is_superuser": false,
	})
	insert("workspaces", map[string]any{
		"id": workspaceID, "name": "Sweep", "slug": workspaceID, "owner_id": userID, "timezone": "UTC",
		"background_color": "#3f76ff", "created_at": now, "updated_at": now,
	})

	const link = "https://bucket.invalid/export.zip"
	due := now.AddDate(0, 0, -exportLinkLifetimeDays)
	exports := []struct {
		name      string
		createdAt time.Time
		deletedAt any
		keepsLink bool
	}{
		{name: "expired", createdAt: due.AddDate(0, 0, -30)},
		{name: "expiring this second", createdAt: due},
		{name: "still good", createdAt: due.Add(time.Second), keepsLink: true},
		{name: "deleted", createdAt: due.AddDate(0, 0, -30), deletedAt: now, keepsLink: true},
	}
	ids := make([]string, len(exports))
	for index, export := range exports {
		ids[index] = identifier()
		insert("exporters", map[string]any{
			"id": ids[index], "workspace_id": workspaceID, "initiated_by_id": userID, "token": ids[index],
			"type": "issue_exports", "provider": "csv", "status": "completed", "reason": "",
			"key": "key-" + ids[index], "url": link,
			"created_at": export.createdAt, "updated_at": export.createdAt, "deleted_at": export.deletedAt,
		})
	}

	if err := tasks.deleteOldExportLinks(t.Context(), nil, nil); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	for index, export := range exports {
		var row struct {
			URL    *string `gorm:"column:url"`
			Key    string  `gorm:"column:key"`
			Status string  `gorm:"column:status"`
		}
		if err := transaction.Table("exporters").Where("id = ?", ids[index]).Take(&row).Error; err != nil {
			t.Fatalf("%s: the row is gone: %v", export.name, err)
		}
		if kept := row.URL != nil; kept != export.keepsLink {
			t.Errorf("%s: link kept = %v, want %v", export.name, kept, export.keepsLink)
		}
		if row.Key != "key-"+ids[index] || row.Status != "completed" {
			t.Errorf("%s: the sweep changed more than the link: %+v", export.name, row)
		}
	}
}

// archiveAndClose logs what goes wrong and answers nil, so its queries are asked here one by one. An empty database is enough to prove they name real tables and columns.
func TestTheWorkItemSweepsAgainstTheSchema(t *testing.T) {
	now := time.Date(2026, time.September, 15, 1, 0, 0, 0, time.UTC)
	tasks, _ := nightlyAgainstSchema(t, now)
	if err := tasks.archiveOldIssues(t.Context()); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if err := tasks.closeOldIssues(t.Context()); err != nil {
		t.Fatalf("close: %v", err)
	}
	project, err := newTaskUUID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.staleWorkItems(t.Context(), project, now, now, []string{"completed"}); err != nil {
		t.Fatalf("stale work items: %v", err)
	}
}
