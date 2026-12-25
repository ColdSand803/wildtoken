package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// TestArchiveSemantics 守住管理员依赖的三件事：归档的渠道不再参与路由；归档会把
// 它关掉；取消归档恢复的是它原来的状态，而不是一律当它开着。
func TestArchiveSemantics(t *testing.T) {
	ctx := context.Background()
	db := memoryDB(t)

	newChannel := func(name string) models.UpstreamRow {
		t.Helper()
		input := models.DefaultUpstreamIn()
		input.Name = name
		input.BaseURL = "https://api.example.com"
		if _, err := CreateUpstream(ctx, db, &input); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return byName(t, ctx, db, name)
	}

	on := newChannel("on-before-archiving")
	off := newChannel("off-before-archiving")
	if _, err := SetUpstreamEnabled(ctx, db, off.ID, false); err != nil {
		t.Fatalf("disable: %v", err)
	}

	for _, id := range []int64{on.ID, off.ID} {
		if _, err := SetUpstreamArchived(ctx, db, id, true); err != nil {
			t.Fatalf("archive %d: %v", id, err)
		}
	}

	t.Run("parked channels stop routing", func(t *testing.T) {
		// 两个列表函数都不能带出归档的渠道：ListEnabledUpstreams 给路由选候选
		// 渠道，漏掉它，归档的渠道又会接到请求；ListEnabledUpstreamsInGroup 给
		// /v1/models 汇总模型，漏掉它，会列出请求不到的模型。
		for _, path := range []struct {
			name string
			list func() ([]models.UpstreamRow, error)
		}{
			{"ListEnabledUpstreams", func() ([]models.UpstreamRow, error) {
				return ListEnabledUpstreams(ctx, db)
			}},
			{"ListEnabledUpstreamsInGroup", func() ([]models.UpstreamRow, error) {
				return ListEnabledUpstreamsInGroup(ctx, db, 1)
			}},
		} {
			rows, err := path.list()
			if err != nil {
				t.Fatalf("%s: %v", path.name, err)
			}
			for _, row := range rows {
				if row.Archived == 1 {
					t.Errorf("%s still returns archived channel %s (%d)",
						path.name, row.Name, row.ID)
				}
			}
		}
	})

	// 兜底场景用独立渠道：它要把 enabled 强行写回 1，会污染共享状态。
	leaked := newChannel("archived-but-enabled")
	if _, err := SetUpstreamArchived(ctx, db, leaked.ID, true); err != nil {
		t.Fatal(err)
	}
	t.Run("an archived channel that is switched back on still does not route", func(t *testing.T) {
		/* 归档只把 enabled 置 0，而编辑表单会把 enabled 原样写回。所以
		   "WHERE enabled = 1" 这一个条件挡不住归档渠道——真正的兜底是
		   查询里的 archived = 0。这里把 enabled 强行改回 1，模拟那条泄漏。 */
		if _, err := db.ExecContext(ctx,
			"UPDATE upstreams SET enabled = 1 WHERE name = ?", leaked.Name); err != nil {
			t.Fatal(err)
		}

		for _, path := range []struct {
			name string
			list func() ([]models.UpstreamRow, error)
		}{
			{"ListEnabledUpstreams", func() ([]models.UpstreamRow, error) {
				return ListEnabledUpstreams(ctx, db)
			}},
			{"ListEnabledUpstreamsInGroup", func() ([]models.UpstreamRow, error) {
				return ListEnabledUpstreamsInGroup(ctx, db, 1)
			}},
		} {
			rows, err := path.list()
			if err != nil {
				t.Fatalf("%s: %v", path.name, err)
			}
			for _, row := range rows {
				if row.Name == leaked.Name {
					t.Errorf("%s returns an archived channel that was switched back on",
						path.name)
				}
			}
		}
	})

	t.Run("archiving switches off and remembers", func(t *testing.T) {
		for name, wantPrevious := range map[string]int64{
			"on-before-archiving":  1,
			"off-before-archiving": 0,
		} {
			row := byName(t, ctx, db, name)
			if row.Enabled != 0 {
				t.Errorf("%s: enabled=%d after archiving, want 0", name, row.Enabled)
			}
			if row.Archived != 1 {
				t.Errorf("%s: archived=%d, want 1", name, row.Archived)
			}
			if row.ArchivedPrevEnabled == nil || *row.ArchivedPrevEnabled != wantPrevious {
				t.Errorf("%s: archived_prev_enabled=%v, want %d — this is what unarchiving restores",
					name, row.ArchivedPrevEnabled, wantPrevious)
			}
		}
	})

	t.Run("unarchiving restores the remembered state", func(t *testing.T) {
		if _, err := SetUpstreamArchived(ctx, db, byName(t, ctx, db, "on-before-archiving").ID, false); err != nil {
			t.Fatal(err)
		}
		if row := byName(t, ctx, db, "on-before-archiving"); row.Enabled != 1 {
			t.Errorf("enabled=%d after restoring, want 1", row.Enabled)
		}

		if _, err := SetUpstreamArchived(ctx, db, byName(t, ctx, db, "off-before-archiving").ID, false); err != nil {
			t.Fatal(err)
		}
		row := byName(t, ctx, db, "off-before-archiving")
		if row.Enabled != 0 {
			t.Errorf("enabled=%d after restoring, want 0 — a channel that was off must not come back on",
				row.Enabled)
		}
		if row.ArchivedPrevEnabled != nil {
			t.Errorf("archived_prev_enabled=%v after restoring, want NULL", row.ArchivedPrevEnabled)
		}
	})

	t.Run("a restored channel routes again", func(t *testing.T) {
		rows, err := ListEnabledUpstreams(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range rows {
			if row.Name == "on-before-archiving" {
				found = true
			}
		}
		if !found {
			t.Error("the restored channel is not routing again")
		}
	})
}

// 重复的请求什么都不做。以前归档两次，会把归档后的 enabled=0 当成原来的状态
// 记下；对从没归档过的渠道取消归档，会把它关掉。两种情况都让启用着的渠道停用了。
func TestArchivingIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db := memoryDB(t)

	input := models.DefaultUpstreamIn()
	input.Name = "twice"
	input.BaseURL = "https://api.example.com"
	if _, err := CreateUpstream(ctx, db, &input); err != nil {
		t.Fatal(err)
	}
	id := byName(t, ctx, db, "twice").ID

	if _, err := SetUpstreamArchived(ctx, db, id, false); err != nil {
		t.Fatal(err)
	}
	if row := byName(t, ctx, db, "twice"); row.Enabled != 1 {
		t.Fatalf("unarchiving a channel that was never archived left enabled=%d", row.Enabled)
	}

	for range 2 {
		if _, err := SetUpstreamArchived(ctx, db, id, true); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := SetUpstreamArchived(ctx, db, id, false); err != nil {
			t.Fatal(err)
		}
	}
	if row := byName(t, ctx, db, "twice"); row.Enabled != 1 || row.Archived != 0 {
		t.Errorf("after archiving and restoring twice: enabled=%d archived=%d, want 1 / 0",
			row.Enabled, row.Archived)
	}
}

// JSON 里把集合写成 null，存进库的也是 null；读回来必须是空集合，控制台才渲染得了。
func TestStoredNullCollectionsReadAsEmpty(t *testing.T) {
	ctx := context.Background()
	db := memoryDB(t)

	if _, err := db.ExecContext(ctx, `INSERT INTO upstreams
        (name, base_url, model_names, model_prefixes, model_mappings, effort_mappings, extra_headers)
        VALUES ('nulls', 'https://api.example.com', 'null', 'null', 'null', 'null', 'null')`); err != nil {
		t.Fatal(err)
	}
	listed, err := ListUpstreams(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(listed[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"model_names", "model_prefixes", "model_mappings",
		"effort_mappings", "extra_headers"} {
		if string(fields[name]) == "null" {
			t.Errorf("%s reads back as null", name)
		}
	}
}

func byName(t *testing.T, ctx context.Context, db *sql.DB, name string) models.UpstreamRow {
	t.Helper()
	row, found, err := GetUpstreamByName(ctx, db, name)
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	if !found {
		t.Fatalf("channel %s not found", name)
	}
	return row
}

// TestAnUpgradedDatabaseGainsTheArchiveColumns 覆盖生产环境真正走的路径：库早已
// 存在，新列是 ensureColumn 加上的，不是 CREATE TABLE 建的。两个新列都必须加上，
// 升级前写的行要读成「未归档」，不能读成 NULL 而让 Scan 失败。
func TestAnUpgradedDatabaseGainsTheArchiveColumns(t *testing.T) {
	db := memoryDB(t)
	ctx := context.Background()

	input := models.DefaultUpstreamIn()
	input.Name = "pre-upgrade"
	input.BaseURL = "https://api.example.com"
	created, err := CreateUpstream(ctx, db, &input)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	for _, column := range []string{"archived", "archived_prev_enabled"} {
		if _, err := db.Exec("ALTER TABLE upstreams DROP COLUMN " + column); err != nil {
			t.Fatalf("simulate the older schema (%s): %v", column, err)
		}
	}

	// 服务每次启动都会跑 Init，所以补回这些列得靠它。
	if err := Init(ctx, db); err != nil {
		t.Fatalf("init after upgrade: %v", err)
	}

	for _, column := range []string{"archived", "archived_prev_enabled"} {
		var count int64
		if err := db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info('upstreams') WHERE name = ?", column).
			Scan(&count); err != nil {
			t.Fatalf("inspect %s: %v", column, err)
		}
		if count != 1 {
			t.Errorf("%s was not added to the upgraded table", column)
		}
	}

	// 加列之前写的行，要读成普通的在用渠道，不能因为 NULL 让 Scan 失败，也不能
	// 读成已归档。
	row, found, err := GetUpstream(ctx, db, created.ID)
	if err != nil {
		t.Fatalf("get after upgrade: %v", err)
	}
	if !found {
		t.Fatal("the pre-upgrade row disappeared")
	}
	if row.Archived != 0 || row.ArchivedPrevEnabled != nil {
		t.Errorf("pre-upgrade row reads as archived=%d prev=%v, want 0 and NULL",
			row.Archived, row.ArchivedPrevEnabled)
	}
	if row.Enabled == 0 {
		t.Error("the pre-upgrade row stopped reading as enabled")
	}

	// 它还得照常参与路由：升级不该改变行为。
	rows, err := ListEnabledUpstreams(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	foundInRouting := false
	for _, candidate := range rows {
		if candidate.ID == created.ID {
			foundInRouting = true
		}
	}
	if !foundInRouting {
		t.Error("the pre-upgrade row no longer routes after the upgrade")
	}
}
