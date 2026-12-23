// Package db owns the SQLite schema and every query WildToken issues.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
)

// ensureColumn adds a column when a database created by an older schema lacks it.
func ensureColumn(ctx context.Context, db *sql.DB, table, column, definition string) error {
	var exists int64
	query := fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name = ?", table)
	if err := db.QueryRowContext(ctx, query, column).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	_, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition))
	return err
}

// seedPromptTemplatesOnce inserts the starting model-test templates, but only
// into a table that has never held any.
//
// Seeding on every start meant a template the operator deleted came back at the
// next restart, and one they renamed came back alongside the rename as a
// duplicate. ON CONFLICT(name) DO NOTHING protects a row that still exists; it
// says nothing about one that was removed on purpose. These rows are starting
// examples, not an invariant to restore.
//
// An empty table is not proof of a new one: the operator may have deleted every
// row. AUTOINCREMENT leaves a sqlite_sequence entry behind once any row was
// written, which is what tells the two apart.
func seedPromptTemplatesOnce(ctx context.Context, db *sql.DB) error {
	var used int64
	if err := db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM model_test_prompt_templates) +
		        (SELECT COUNT(*) FROM sqlite_sequence WHERE name = 'model_test_prompt_templates')`).
		Scan(&used); err != nil {
		return fmt.Errorf("count prompt templates: %w", err)
	}
	if used != 0 {
		return nil
	}
	if _, err := db.ExecContext(ctx, seedModelTestPromptTemplates); err != nil {
		return fmt.Errorf("seed prompt templates: %w", err)
	}
	return nil
}

// Init creates the current database schema, seeds defaults, and enables the
// SQLite runtime settings WildToken depends on.
func Init(ctx context.Context, db *sql.DB) error {
	statements := []string{
		// First: journal_mode or the first table would write page 1 of a new
		// file and fix it without auto-vacuum.
		incrementalVacuum,
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		createUpstreams,
		createUpstreamKeys,
		createUpstreamKeysIndex,
		createModelTestPromptTemplates,
		createAdminCredential,
		"CREATE INDEX IF NOT EXISTS idx_upstreams_enabled_priority ON upstreams(enabled, priority, id);",
		createRequestLogs,
		createLogMetas,
		createLogChunks,
		createRequestLogSnapshots,
		createRequestLogBodies,
		// The keep-count cleanup walks the newest rows that still have bodies.
		"CREATE INDEX IF NOT EXISTS idx_request_log_snapshots_uncleared ON request_log_snapshots(request_log_id) WHERE bodies_cleared = 0;",
		"CREATE INDEX IF NOT EXISTS idx_request_logs_created_at ON request_logs(created_at);",
		"CREATE INDEX IF NOT EXISTS idx_request_logs_upstream_created_at ON request_logs(upstream_id, created_at);",
		// The DESC pair these replace was never used. id is the rowid, which
		// every index entry already carries, so the ASC indexes are (created_at,
		// id) and (upstream_id, created_at, id) — a reverse scan of either
		// satisfies ORDER BY created_at DESC, id DESC without a sort. The
		// planner picked the ASC index even when both were present.
		//
		// Measured on 200k rows: dropping them left every query plan unchanged
		// with no temporary B-tree, halved the time to insert 50k rows, and
		// returned 20 MB of the 37 MB the indexes occupied. request_logs takes
		// a row per proxied request, so that write cost was on the hot path.
		"DROP INDEX IF EXISTS idx_request_logs_created_at_id_desc;",
		"DROP INDEX IF EXISTS idx_request_logs_upstream_created_at_id_desc;",
		// downstream_token_id carries ON DELETE SET NULL. Without an index
		// SQLite has to scan every log row to apply it, so deleting one token
		// took the write lock for as long as that scan, with every proxied
		// request's log write queued behind it.
		"CREATE INDEX IF NOT EXISTS idx_request_logs_downstream_token_created_at ON request_logs(downstream_token_id, created_at);",
		// The log page's client filter, and the list of clients it offers.
		// created_at is in it because the page sorts by it: on client_type
		// alone, a page of pi (120k of 232k rows) sorted all of them, 33 ms
		// against 0.2 ms.
		"CREATE INDEX IF NOT EXISTS idx_request_logs_client_created_at ON request_logs(client_type, created_at);",
		createAPITokens,
		createResponseRoutes,
		"CREATE INDEX IF NOT EXISTS idx_response_routes_upstream ON response_routes(upstream_id);",
		createGroups,
		seedDefaultGroup,
		createUpstreamGroups,
		createUpstreamGroupsIndex,
		// Ordered after the creates: the index goes before the table it is on, so a
		// drop cannot leave an index referring to a table that is gone.
		dropModelPricesIndex,
		dropModelPrices,
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("schema statement failed: %w", err)
		}
	}

	if err := seedPromptTemplatesOnce(ctx, db); err != nil {
		return err
	}

	for _, column := range []struct{ name, definition string }{
		{"weight", "INTEGER NOT NULL DEFAULT 100 CHECK (weight BETWEEN 0 AND 10000)"},
		{"auto_weight_enabled", "INTEGER NOT NULL DEFAULT 1 CHECK (auto_weight_enabled IN (0, 1))"},
		// NULL means the channel is not rate-limited; the stored shape is the
		// operator's expression ("100/m"), mirroring api_tokens.rate_limit.
		{"rate_limit", "TEXT"},
		// Reasoning-effort rewrites, as a JSON object keyed by the downstream
		// value in lower case ({"max":"xhigh"}). The default is an empty object
		// so a row created by an older schema reads as "forward unchanged"
		// rather than as a JSON parse failure.
		{"effort_mappings", "TEXT NOT NULL DEFAULT '{}'"},
		// A channel taken out of routing without being deleted. Archiving sets
		// enabled = 0 and stashes what it was here, so unarchiving restores that
		// instead of assuming the channel used to route. NULL means "not
		// archived", which is also what a fresh column reads as.
		{"archived", "INTEGER NOT NULL DEFAULT 0 CHECK (archived IN (0, 1))"},
		{"archived_prev_enabled", "INTEGER"},
	} {
		if err := ensureColumn(ctx, db, "upstreams", column.name, column.definition); err != nil {
			return err
		}
	}
	if err := migrateUpstreamKeys(ctx, db); err != nil {
		return err
	}

	for _, column := range []struct{ name, definition string }{
		{"request_model", "TEXT"},
		{"upstream_model", "TEXT"},
		// The effort actually sent upstream, which differs from reasoning_effort
		// only when the channel's effort mapping rewrote it. NULL means "the
		// same as the request asked for".
		{"upstream_reasoning_effort", "TEXT"},
		{"prompt_cached_tokens", "INTEGER"},
		{"cache_creation_tokens", "INTEGER"},
		{"completion_reasoning_tokens", "INTEGER"},
		// Rows written before these columns existed keep them NULL. That is the
		// only honest value: their timings were never sampled, and the console
		// reports the stage as unavailable rather than deriving one.
		{"request_uid", "TEXT"},
		{"attempt_index", "INTEGER"},
		{"pre_upstream_ms", "INTEGER"},
		{"upstream_headers_ms", "INTEGER"},
		// A legacy row's NULL here reads as "this attempt did not fail", which is
		// wrong for the failures among them but is the only value that does not
		// invent a stage. The console shows the stage as unavailable rather than
		// guessing one from the status.
		{"failure_stage", "TEXT"},
		{"failure_retryable", "INTEGER"},
		// Retired columns from the removed cost-estimation feature. Still ensured
		// rather than dropped: CREATE TABLE declares them for a fresh install, so an
		// instance upgraded from before they existed has to gain them too, or the two
		// would have different schemas. That difference is what the backup's schema
		// fingerprint compares, and it would make a snapshot from one instance look
		// incompatible with the other over three columns nothing reads.
		{"cost_micros", "INTEGER"},
		{"cost_currency", "TEXT"},
		{"pricing_rule_id", "INTEGER"},
		// Client address. NULL on rows written before this column existed, which
		// the console renders as a dash rather than inventing an address.
		{"client_ip", "TEXT"},
		// The client named in X-Real-Client, beside the one client_type reads
		// from the headers. NULL when the caller named none, and on older rows.
		{"declared_client", "TEXT"},
		// The key an attempt used: 0 and '' for a channel without keys or a row
		// from before them. The name is a copy, so it outlives a rename.
		{"upstream_key_id", "INTEGER NOT NULL DEFAULT 0"},
		{"upstream_key_name", "TEXT NOT NULL DEFAULT ''"},
		// A failed attempt is logged on its own row before the next one runs.
		// request_id ties those rows to the one recording how the request
		// ended; retried = 1 marks the attempts, which request counts skip.
		// Older rows carry NULL and 0: each counts as a request, as before.
		{"request_id", "INTEGER"},
		{"retried", "INTEGER NOT NULL DEFAULT 0 CHECK (retried IN (0, 1))"},
	} {
		if err := ensureColumn(ctx, db, "request_logs", column.name, column.definition); err != nil {
			return err
		}
	}
	// The detail view lists a request's attempts; only proxied rows have an id.
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_request_logs_request_id
        ON request_logs(request_id) WHERE request_id IS NOT NULL`); err != nil {
		return err
	}
	if err := ensureUsageHourly(ctx, db); err != nil {
		return err
	}
	if err := splitCancelled(ctx, db); err != nil {
		return err
	}
	if err := ensureStatsHourly(ctx, db); err != nil {
		return err
	}

	if err := ensureColumn(ctx, db, "api_tokens", "expires_at", "TEXT"); err != nil {
		return err
	}
	// A token reaches only its own group's channels. The column is added without
	// a foreign key because SQLite cannot attach one to an existing table; the
	// stores enforce the reference instead.
	if err := ensureColumn(ctx, db, "api_tokens", "group_id", "INTEGER"); err != nil {
		return err
	}
	// The running total is kept on the token rather than aggregated from
	// request_logs: logs are pruned by the retention policy, which would make a
	// quota silently refill once its usage aged out.
	for _, column := range []struct{ name, definition string }{
		{"used_tokens", "INTEGER NOT NULL DEFAULT 0"},
		{"limit_tokens", "INTEGER"},
		{"rate_limit", "TEXT"},
		// Defaulted to '[]' so an upgraded database reads as unrestricted, which
		// is how every existing credential behaved before the column. NOT NULL is
		// deliberately not asserted here: ALTER TABLE ADD COLUMN with a default
		// fills existing rows, but a row written by an older binary against a
		// newer file would still carry NULL, and ParseAllowedModels folds NULL
		// into unrestricted rather than depending on the constraint.
		{"allowed_models", "TEXT DEFAULT '[]'"},
		// Defaulted to the legacy behaviour, so an upgraded database keeps treating
		// every limit as a lifetime total until an operator chooses a cycle. The
		// CHECK is omitted on the migrated column because SQLite cannot add a
		// constrained column to a populated table; the stores validate instead, and
		// an unrecognised value reads as 'none' rather than as an unpredictable
		// reset.
		{"quota_period", "TEXT DEFAULT 'none'"},
		{"quota_timezone", "TEXT DEFAULT 'UTC'"},
		{"quota_period_key", "TEXT DEFAULT ''"},
	} {
		if err := ensureColumn(ctx, db, "api_tokens", column.name, column.definition); err != nil {
			return err
		}
	}
	if err := MigrateLegacyTokenStorage(ctx, db); err != nil {
		return err
	}

	// Existing rows join the default group, so an upgraded database keeps
	// routing exactly as it did before groups existed.
	for _, statement := range []string{backfillUpstreamGroups, backfillTokenGroups} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}

	if _, err := db.ExecContext(ctx, runtimeSettingsTable("runtime_settings")); err != nil {
		return err
	}
	for _, column := range []struct{ name, definition string }{
		{"max_retries", "INTEGER NOT NULL DEFAULT 1 CHECK (max_retries BETWEEN 0 AND 5)"},
		{"same_upstream_retry_interval_ms", "INTEGER NOT NULL DEFAULT 1000 CHECK (same_upstream_retry_interval_ms BETWEEN 0 AND 60000)"},
		{"auto_weight_failure_penalty", "INTEGER NOT NULL DEFAULT 20 CHECK (auto_weight_failure_penalty BETWEEN 0 AND 100)"},
		{"auto_weight_success_increment", "INTEGER NOT NULL DEFAULT 5 CHECK (auto_weight_success_increment BETWEEN 0 AND 100)"},
		{"auto_weight_recovery_increment", "INTEGER NOT NULL DEFAULT 10 CHECK (auto_weight_recovery_increment BETWEEN 0 AND 100)"},
		{"auto_weight_recovery_interval_seconds", "INTEGER NOT NULL DEFAULT 60 CHECK (auto_weight_recovery_interval_seconds BETWEEN 1 AND 3600)"},
		{"proxy_enabled", "INTEGER NOT NULL DEFAULT 0 CHECK (proxy_enabled IN (0, 1))"},
		{"proxy_url", "TEXT NOT NULL DEFAULT ''"},
		{"load_balance_strategy", "TEXT NOT NULL DEFAULT 'weighted' " +
			"CHECK (load_balance_strategy IN ('weighted', 'least_latency'))"},
		// 0 means "inherit the startup config"; existing rows keep behaving as before.
		{"default_upstream_timeout_seconds", "INTEGER NOT NULL DEFAULT 0 CHECK (default_upstream_timeout_seconds BETWEEN 0 AND 3600)"},
		{"image_storage_max_mb", "INTEGER NOT NULL DEFAULT 10240 CHECK (image_storage_max_mb BETWEEN 0 AND 1048576)"},
		{"dashboard_multiplier", "REAL NOT NULL DEFAULT 1 CHECK (dashboard_multiplier > 0 AND dashboard_multiplier <= 1000)"},
	} {
		if err := ensureColumn(ctx, db, "runtime_settings", column.name, column.definition); err != nil {
			return err
		}
	}
	if err := widenRuntimeSettingsLimits(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, seedRuntimeSettings); err != nil {
		return err
	}

	return migrateLegacyLogPayloads(ctx, db)
}

// widenRuntimeSettingsLimits rebuilds a settings table whose CHECK constraints
// still carry the log limits of a release that stored bodies whole: at most
// 10,000 rows with bodies and 1 MiB per body.
//
// SQLite cannot alter a constraint, so the table is recreated under another
// name, filled by column name — a database that gained columns through
// ensureColumn has them at the end, not where the definition puts them — and
// renamed into place, all in one transaction.
func widenRuntimeSettingsLimits(ctx context.Context, db *sql.DB) error {
	var definition string
	if err := db.QueryRowContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'runtime_settings'").
		Scan(&definition); err != nil {
		return fmt.Errorf("read the settings table definition: %w", err)
	}
	// A substring test rather than a comparison: after the rename SQLite keeps
	// the table name quoted in the stored definition.
	if strings.Contains(definition, keepCountCheck) && strings.Contains(definition, maxBytesCheck) {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	columns := "id, " + runtimeSettingsColumns
	for _, statement := range []string{
		runtimeSettingsTable("runtime_settings_widened"),
		"INSERT INTO runtime_settings_widened (" + columns + ") SELECT " + columns + " FROM runtime_settings",
		"DROP TABLE runtime_settings",
		"ALTER TABLE runtime_settings_widened RENAME TO runtime_settings",
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("widen the settings limits: %w", err)
		}
	}
	return tx.Commit()
}

// incrementalVacuum asks for incremental auto-vacuum. The mode belongs to the
// file, and asking opens a write transaction that rewrites page 1 even when the
// mode is already set, so it is asked only where a file is made or rebuilt,
// never once per connection.
const incrementalVacuum = "PRAGMA auto_vacuum = INCREMENTAL;"

// vacuum runs a VACUUM statement on a connection that asked for incremental
// auto-vacuum. VACUUM gives the file it builds the mode its connection asked
// for, or the source's mode when it asked for none, so this is what turns a
// database from before incremental mode into one.
func vacuum(ctx context.Context, database *sql.DB, statement string, args ...any) error {
	conn, err := database.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, incrementalVacuum); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, statement, args...)
	return err
}

// CheckAutoVacuum warns when incremental auto-vacuum is not active, which means
// deleted log pages are never returned to the filesystem.
func CheckAutoVacuum(ctx context.Context, db *sql.DB) error {
	var mode int64
	if err := db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil {
		return err
	}
	if mode != 2 {
		slog.Warn("SQLite incremental auto-vacuum is not active; run a maintenance VACUUM once",
			"sqlite_auto_vacuum", mode)
	}
	return nil
}
