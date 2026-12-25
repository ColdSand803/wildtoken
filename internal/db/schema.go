// Package db 负责 SQLite 表结构，以及 WildToken 发出的所有查询。
package db

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
)

// ensureColumn 在旧表结构建的库缺少某一列时把它补上。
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

// seedPromptTemplatesOnce 写入初始的模型测试模板，但只写进从没有过模板的表。
//
// 以前每次启动都写，管理员删掉的模板重启后又回来了；改过名的，原名那份会再
// 冒出来，和改名后的重复。ON CONFLICT(name) DO NOTHING 只保护还在的行，管不了
// 特意删掉的。这些行只是入门示例，不是必须恢复的内容。
//
// 表是空的，不代表它是新的：管理员可能把行都删了。只要写过一行，AUTOINCREMENT
// 就会在 sqlite_sequence 里留下记录，两种情况靠它区分。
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

// Init 建出当前的表结构，写入默认数据，并打开 WildToken 依赖的 SQLite 运行参数。
func Init(ctx context.Context, db *sql.DB) error {
	statements := []string{
		// 必须排在最前：否则 journal_mode 或第一张表会先写下新文件的第 1 页，
		// 文件就此定成不带 auto-vacuum。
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
		// 按保留条数清理时，要从新到旧遍历仍有正文的行。
		"CREATE INDEX IF NOT EXISTS idx_request_log_snapshots_uncleared ON request_log_snapshots(request_log_id) WHERE bodies_cleared = 0;",
		"CREATE INDEX IF NOT EXISTS idx_request_logs_created_at ON request_logs(created_at);",
		"CREATE INDEX IF NOT EXISTS idx_request_logs_upstream_created_at ON request_logs(upstream_id, created_at);",
		// 上面两条索引取代的那对 DESC 索引从来没用上。id 就是 rowid，每个索引项
		// 本来就带着它，所以两条 ASC 索引实际是 (created_at, id) 和
		// (upstream_id, created_at, id)，反向扫描哪一条都能满足 ORDER BY
		// created_at DESC, id DESC，不用排序。两种索引都在时，查询规划器选的
		// 也是 ASC。
		//
		// 在 20 万行上实测：删掉它们，查询计划全都没变，也没出现临时 B 树；插入
		// 5 万行的耗时减半；索引占用的 37 MB 里腾出了 20 MB。request_logs 每个
		// 代理请求写一行，这份写入开销就在热路径上。
		"DROP INDEX IF EXISTS idx_request_logs_created_at_id_desc;",
		"DROP INDEX IF EXISTS idx_request_logs_upstream_created_at_id_desc;",
		// downstream_token_id 带 ON DELETE SET NULL。没有索引时，SQLite 要扫描
		// 全部日志行才能执行它，删一个令牌，写锁就要占到扫描结束，期间每个代理
		// 请求的日志写入都在后面排队。
		"CREATE INDEX IF NOT EXISTS idx_request_logs_downstream_token_created_at ON request_logs(downstream_token_id, created_at);",
		// 供日志页按客户端筛选，也供它列出可选的客户端。带上 created_at 是因为
		// 页面按它排序：只索引 client_type 时，取一页 pi 的日志（23.2 万行里它
		// 占 12 万）要把它们全部排序，耗时 33 ms，带上后是 0.2 ms。
		"CREATE INDEX IF NOT EXISTS idx_request_logs_client_created_at ON request_logs(client_type, created_at);",
		createAPITokens,
		createResponseRoutes,
		"CREATE INDEX IF NOT EXISTS idx_response_routes_upstream ON response_routes(upstream_id);",
		createGroups,
		seedDefaultGroup,
		createUpstreamGroups,
		createUpstreamGroupsIndex,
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
		// NULL 表示渠道不限速；存的是管理员填的限速表达式（"100/m"），与
		// api_tokens.rate_limit 相同。
		{"rate_limit", "TEXT"},
		// 思考强度的改写规则，JSON 对象，键是下游给的值，转成小写
		// （{"max":"xhigh"}）。默认是空对象，旧表结构建的行读出来就是「原样
		// 转发」，而不是 JSON 解析失败。
		{"effort_mappings", "TEXT NOT NULL DEFAULT '{}'"},
		// 渠道退出路由但不删除。归档把 enabled 置 0，原来的值存进
		// archived_prev_enabled，取消归档时照它恢复，不假定渠道原先在参与路由。
		// NULL 表示「未归档」，刚加上的列读出来也是 NULL。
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
		// 实际发给上游的思考强度，只有渠道的思考强度映射改写过它，才会与
		// reasoning_effort 不同。NULL 表示「与请求要的相同」。
		{"upstream_reasoning_effort", "TEXT"},
		{"prompt_cached_tokens", "INTEGER"},
		{"cache_creation_tokens", "INTEGER"},
		{"completion_reasoning_tokens", "INTEGER"},
		// 客户端地址。加这一列之前写入的行是 NULL，控制台显示成短横线，不编造地址。
		{"client_ip", "TEXT"},
		// X-Real-Client 里声明的客户端，与 client_type 从请求头认出的那个并列
		// 记录。调用方没有声明时为 NULL，旧行也是 NULL。
		{"declared_client", "TEXT"},
		// 这次尝试用的 Key。渠道没有 Key，或者这一行写在有 Key 表之前，就是
		// 0 和 ''。名称存的是副本，Key 改名后仍是当时的名字。
		{"upstream_key_id", "INTEGER NOT NULL DEFAULT 0"},
		{"upstream_key_name", "TEXT NOT NULL DEFAULT ''"},
		// 失败的尝试在下一次尝试开始之前单独记一行。request_id 把这些行和记录
		// 请求最终结果的那行连起来；retried = 1 标记这些尝试，统计请求数时跳过。
		// 旧行里是 NULL 和 0，照旧每行算一个请求。
		{"request_id", "INTEGER"},
		{"retried", "INTEGER NOT NULL DEFAULT 0 CHECK (retried IN (0, 1))"},
	} {
		if err := ensureColumn(ctx, db, "request_logs", column.name, column.definition); err != nil {
			return err
		}
	}
	// 详情页要列出一个请求的各次尝试；只有代理请求的行才有 request_id。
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
	// 令牌只能用自己分组里的渠道。加这一列时没带外键，因为 SQLite 不能给已有的
	// 表加外键，引用是否有效改由存储层保证。
	if err := ensureColumn(ctx, db, "api_tokens", "group_id", "INTEGER"); err != nil {
		return err
	}
	// 累计用量记在令牌上，不从 request_logs 汇总：日志会按保留期清理，靠它汇总
	// 的话，用量一过期，额度就悄悄恢复了。
	for _, column := range []struct{ name, definition string }{
		{"used_tokens", "INTEGER NOT NULL DEFAULT 0"},
		{"limit_tokens", "INTEGER"},
		{"rate_limit", "TEXT"},
		// 允许请求的模型名，JSON 数组；为空表示不限。
		{"allowed_models", "TEXT NOT NULL DEFAULT '[]'"},
	} {
		if err := ensureColumn(ctx, db, "api_tokens", column.name, column.definition); err != nil {
			return err
		}
	}
	if err := MigrateLegacyTokenStorage(ctx, db); err != nil {
		return err
	}

	// 已有的行并入默认分组，升级后的库路由方式与没有分组时完全一样。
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
		// 0 表示「沿用启动配置」；已有的行行为不变。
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

// widenRuntimeSettingsLimits 重建 CHECK 约束仍是旧日志上限的设置表。旧上限来自
// 整份存正文的版本：最多 10,000 行带正文，每份正文最大 1 MiB。
//
// SQLite 不能修改约束，所以换个表名重建，按列名把数据填过去，再改回原名，全在
// 一个事务里。按列名填，是因为经 ensureColumn 补列的库里，补上的列排在末尾，
// 不在定义所写的位置。
func widenRuntimeSettingsLimits(ctx context.Context, db *sql.DB) error {
	var definition string
	if err := db.QueryRowContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'runtime_settings'").
		Scan(&definition); err != nil {
		return fmt.Errorf("read the settings table definition: %w", err)
	}
	// 用子串判断，不做整体比较：改名之后，SQLite 保存的定义里表名带着引号。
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

// incrementalVacuum 请求增量 auto-vacuum。模式属于文件，而且即使已经是这个模式，
// 再请求也会开一个写事务重写第 1 页，所以只在新建或重建文件时请求，绝不每条连接
// 都做一次。
const incrementalVacuum = "PRAGMA auto_vacuum = INCREMENTAL;"

// vacuum 在请求过增量 auto-vacuum 的连接上执行一条 VACUUM 语句。VACUUM 建出的
// 文件采用该连接请求的模式，没请求过就沿用源文件的模式，所以早于增量模式的库要
// 靠它转过来。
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

// CheckAutoVacuum 在增量 auto-vacuum 没有生效时告警，那意味着删日志空出的页永远
// 不会还给文件系统。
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
