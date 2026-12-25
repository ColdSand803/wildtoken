package db

import (
	"context"
	"strings"
	"testing"
)

func TestInitDropsTheUnusedDescendingIndexes(t *testing.T) {
	database := memoryDB(t)
	ctx := context.Background()

	// 旧版建的库里有这些索引。Init 必须把它们删掉，光是不再创建还不够，否则现有
	// 部署会永远承担它们的写入开销。
	for _, statement := range []string{
		"CREATE INDEX IF NOT EXISTS idx_request_logs_created_at_id_desc ON request_logs(created_at DESC, id DESC);",
		"CREATE INDEX IF NOT EXISTS idx_request_logs_upstream_created_at_id_desc ON request_logs(upstream_id, created_at DESC, id DESC);",
	} {
		if _, err := database.ExecContext(ctx, statement); err != nil {
			t.Fatalf("recreate legacy index: %v", err)
		}
	}

	if err := Init(ctx, database); err != nil {
		t.Fatalf("init: %v", err)
	}

	for _, name := range []string{
		"idx_request_logs_created_at_id_desc",
		"idx_request_logs_upstream_created_at_id_desc",
	} {
		var count int64
		if err := database.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?",
			name).Scan(&count); err != nil {
			t.Fatalf("lookup %s: %v", name, err)
		}
		if count != 0 {
			t.Errorf("index %s survived Init", name)
		}
	}

	// 真正在用的索引要留下。
	for _, name := range []string{
		"idx_request_logs_created_at",
		"idx_request_logs_upstream_created_at",
		"idx_request_logs_downstream_token_created_at",
	} {
		var count int64
		if err := database.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?",
			name).Scan(&count); err != nil {
			t.Fatalf("lookup %s: %v", name, err)
		}
		if count != 1 {
			t.Errorf("index %s is missing", name)
		}
	}
}

func TestNewestFirstListingNeedsNoTemporarySort(t *testing.T) {
	database := memoryDB(t)
	ctx := context.Background()

	// 删掉的索引当初就是为这种排序建的。id 就是 rowid，每条索引项本来就带着它，
	// 所以倒着扫 ASC 索引就够了：要确认的是这里不出现排序。
	for _, query := range []string{
		"SELECT id FROM request_logs ORDER BY created_at DESC, id DESC LIMIT 51",
		"SELECT id FROM request_logs WHERE upstream_id = 2 ORDER BY created_at DESC, id DESC LIMIT 51",
	} {
		rows, err := database.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query)
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		var plan string
		for rows.Next() {
			var id, parent, notUsed int64
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				rows.Close()
				t.Fatalf("scan: %v", err)
			}
			plan += detail + "\n"
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("query needs a temporary sort:\n%s", plan)
		}
	}
}
