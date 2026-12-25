package db

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// queryPlan 取出 EXPLAIN QUERY PLAN 的 detail，每条一行。
func queryPlan(t *testing.T, database *sql.DB, query string) string {
	t.Helper()
	rows, err := database.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()

	var plan strings.Builder
	for rows.Next() {
		var id, parent, notUsed int64
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan: %v", err)
		}
		plan.WriteString(detail + "\n")
	}
	return plan.String()
}

func TestLogClientTypesListsEachTypeOnceInNameOrder(t *testing.T) {
	database := memoryDB(t)
	ctx := context.Background()

	if types, err := LogClientTypes(ctx, database); err != nil || types == nil || len(types) != 0 {
		t.Fatalf("no logs: %#v, %v; want an empty list", types, err)
	}

	for _, clientType := range []string{"pi", "claude", "pi", "axonhub", "claude"} {
		if _, err := database.ExecContext(ctx,
			"INSERT INTO request_logs (method, path, client_type) VALUES ('POST', 'chat/completions', ?)",
			clientType); err != nil {
			t.Fatal(err)
		}
	}
	types, err := LogClientTypes(ctx, database)
	if err != nil || !slices.Equal(types, []string{"axonhub", "claude", "pi"}) {
		t.Fatalf("types = %v, %v", types, err)
	}
}

// 列客户端类型时，每种只在索引里定位一条；要是扫描，每次打开日志页都得读遍所有
// 日志行。
func TestLogClientTypesSeeksTheIndex(t *testing.T) {
	plan := queryPlan(t, memoryDB(t), logClientTypesQuery)
	if strings.Contains(plan, "SCAN request_logs") ||
		!strings.Contains(plan, "idx_request_logs_client_created_at") {
		t.Errorf("the list reads more than the index:\n%s", plan)
	}
}

// 只看一种客户端时，一页日志按索引顺序直接取出。索引只建在 client_type 上的话，
// 常见客户端每翻一页，都要把它的行全部取出来排序。
func TestClientFilterPagesWithoutSorting(t *testing.T) {
	database := memoryDB(t)
	for _, query := range []string{
		"SELECT " + logListColumns + " FROM request_logs WHERE 1 = 1 AND client_type = 'pi'" +
			" ORDER BY created_at DESC, id DESC LIMIT 51 OFFSET 0",
		"SELECT " + logListColumns + " FROM request_logs WHERE 1 = 1 AND client_type = 'pi'" +
			" AND (created_at < '2026-11-05' OR (created_at = '2026-11-05' AND id < 9))" +
			" ORDER BY created_at DESC, id DESC LIMIT 51",
	} {
		plan := queryPlan(t, database, query)
		if strings.Contains(plan, "TEMP B-TREE") ||
			!strings.Contains(plan, "idx_request_logs_client_created_at") {
			t.Errorf("client page plan:\n%s", plan)
		}
	}
}
