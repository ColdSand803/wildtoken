package proxy

import (
	"math"
	"strings"
	"testing"

	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

func TestLiveRateSeedsAndKeepsTheInclusiveCutoff(t *testing.T) {
	database := loggingTestDB(t)
	ctx := t.Context()
	const now = 1_700_001_000
	add := func(second, status, tokens int64) {
		t.Helper()
		_, err := database.Exec(`INSERT INTO request_logs (method, path, created_at, status_code, total_tokens)
			VALUES ('POST', 'responses', datetime(?, 'unixepoch'), ?, ?)`, second, status, tokens)
		if err != nil {
			t.Fatal(err)
		}
	}
	record := func(second int64, status, used int32) persistedLogRecord {
		return persistedLogRecord{second: second, event: LogStreamEvent{Log: models.RequestLogOut{
			StatusCode: &status, TotalTokens: &used,
		}}}
	}
	var window logRateWindow
	check := func(at int64, batch []persistedLogRecord, requests, tokens int64) {
		t.Helper()
		rate, err := window.advance(ctx, database, at, batch)
		if err != nil || rate != (db.RecentLogRate{RequestCount: requests, TotalTokens: tokens}) {
			t.Fatalf("at %d: rate %+v, err %v; want %d requests and %d tokens", at, rate, err, requests, tokens)
		}
	}
	add(now-61, 200, 11)
	add(now-60, 200, 13)
	add(now, 200, 17)
	check(now, []persistedLogRecord{record(now, 200, 17)}, 2, 30)
	// Only the incoming batch, not the database, is consulted on advance.
	add(now+1, 201, 19)
	add(now+1, 502, 99)
	add(now+1, 200, 23)
	check(now+1, []persistedLogRecord{record(now+1, 201, 19), record(now+1, 502, 99)}, 2, 36)
	check(now-1, nil, 5, 83)
	check(now+62, nil, 0, 0)
}

func TestLogBatchUpdatesEachQuotaOnceAndKeepsIntegerTotals(t *testing.T) {
	database := loggingTestDB(t)
	ctx := t.Context()
	makeToken := func(name string) int64 {
		t.Helper()
		token, err := db.CreateToken(ctx, database, &models.APITokenIn{Name: name, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return token.ID
	}
	a, b := makeToken("a"), makeToken("b")
	if _, err := database.Exec("UPDATE api_tokens SET used_tokens = ? WHERE id = ?", int64(math.MaxInt64-1), a); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`CREATE TABLE quota_writes (id INTEGER NOT NULL);
		CREATE TRIGGER audit_quota AFTER UPDATE OF used_tokens ON api_tokens
		BEGIN INSERT INTO quota_writes VALUES (new.id); END;`); err != nil {
		t.Fatal(err)
	}
	entries := []LogEntry{
		{Method: "POST", Path: "responses", DownstreamTokenID: &a, TotalTokens: ptrTo(int32(2))},
		{Method: "POST", Path: "responses", DownstreamTokenID: &b, TotalTokens: ptrTo(int32(7))},
		{Method: "POST", Path: "responses", DownstreamTokenID: &b, TotalTokens: ptrTo(int32(11))},
	}
	if _, err := insertLogs(ctx, database, entries, map[carriedKey]int64{{TokenID: b}: 3}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]int64{a: math.MaxInt64, b: 21} {
		var used, updates int64
		var storage string
		err := database.QueryRow(`SELECT used_tokens, typeof(used_tokens),
			(SELECT COUNT(*) FROM quota_writes WHERE id = ?) FROM api_tokens WHERE id = ?`, id, id).
			Scan(&used, &storage, &updates)
		if err != nil || storage != "integer" || used != want || updates != 1 {
			t.Errorf("token %d: used=%d type=%s updates=%d err=%v", id, used, storage, updates, err)
		}
	}
}

func TestLogBatchRollsBackWhenAStagedBodyFails(t *testing.T) {
	database := loggingTestDB(t)
	ctx := t.Context()
	token, err := db.CreateToken(ctx, database, &models.APITokenIn{Name: "rollback", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`CREATE TRIGGER reject_second_body BEFORE INSERT ON request_log_bodies
		WHEN new.request_log_id = 2 BEGIN SELECT RAISE(ABORT, 'rejected second body'); END;`); err != nil {
		t.Fatal(err)
	}
	entry := LogEntry{Method: "POST", Path: "responses", DownstreamTokenID: &token.ID, TotalTokens: ptrTo(int32(7)),
		DownstreamRequest: textSnapshot(`{"method":"POST"}`, "body")}
	if _, err := insertLogs(ctx, database, []LogEntry{entry, entry}, nil); err == nil || !strings.Contains(err.Error(), "rejected second body") {
		t.Fatalf("expected the second body to fail: %v", err)
	}
	for _, table := range []string{"request_logs", "request_log_snapshots", "request_log_bodies", "log_metas", "log_chunks", "usage_hourly", "stats_hourly"} {
		if count := countRows(t, database, "SELECT COUNT(*) FROM "+table); count != 0 {
			t.Errorf("%s kept %d rows after rollback", table, count)
		}
	}
	if used := countRows(t, database, "SELECT used_tokens FROM api_tokens"); used != 0 {
		t.Errorf("used_tokens = %d after rollback", used)
	}
}
