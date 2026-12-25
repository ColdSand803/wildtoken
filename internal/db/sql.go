package db

import (
	"fmt"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// 建表语句，逐字保留，已有的 wildtoken.db 才能原样打开。

const createUpstreams = `
CREATE TABLE IF NOT EXISTS upstreams (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL UNIQUE,
    base_url        TEXT NOT NULL,
    api_key         TEXT,
    model_names     TEXT NOT NULL DEFAULT '[]',
    model_prefixes  TEXT NOT NULL DEFAULT '[]',
    model_mappings  TEXT NOT NULL DEFAULT '{}',
    priority        INTEGER NOT NULL DEFAULT 100,
    weight          INTEGER NOT NULL DEFAULT 100 CHECK (weight BETWEEN 0 AND 10000),
    auto_weight_enabled INTEGER NOT NULL DEFAULT 1 CHECK (auto_weight_enabled IN (0, 1)),
    enabled         INTEGER NOT NULL DEFAULT 1,
    -- 归档让渠道退出路由但不删除。一列记是否归档，另一列记归档前的 enabled，
    -- 取消归档时照它恢复，不假定原先是启用的。
    archived             INTEGER NOT NULL DEFAULT 0 CHECK (archived IN (0, 1)),
    archived_prev_enabled INTEGER,
    extra_headers   TEXT NOT NULL DEFAULT '{}',
    timeout_seconds REAL NOT NULL DEFAULT 300.0,
    created_at      TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
);`

// createUpstreamKeys 建的表存放各渠道的 Key，按 id 顺序使用。一把 Key 都没有的
// 渠道只靠自己的请求头鉴权。
//
// upstreams.api_key 保留下来，存第一把启用的 Key 的副本，没有就是 NULL：早于这
// 张表的版本只认它，而回滚后跑的可能就是那样的版本。
const createUpstreamKeys = `
CREATE TABLE IF NOT EXISTS upstream_keys (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    upstream_id INTEGER NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    name        TEXT NOT NULL DEFAULT '',
    api_key     TEXT NOT NULL,
    enabled     INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);`

const createUpstreamKeysIndex = `CREATE INDEX IF NOT EXISTS idx_upstream_keys_upstream ON upstream_keys(upstream_id, id);`

const createModelTestPromptTemplates = `
CREATE TABLE IF NOT EXISTS model_test_prompt_templates (
    id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, prompt TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (datetime('now')), updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);`

const seedModelTestPromptTemplates = `INSERT INTO model_test_prompt_templates (name, prompt) VALUES
    ('模型能力概览', '请用中文说明你当前使用的模型名称、两项主要能力，以及用户提交复杂任务时应提供的关键信息。使用自然段，不要使用表格、工具或外部引用。总回复不超过 120 个汉字。'),
    ('代码审查', '请审查以下需求的实现风险：一个 HTTP API 需要支持鉴权、超时、错误处理和请求日志。用三条简短建议说明优先级和原因，不要编造未提供的事实。'),
    ('问题排查', '请给出排查 API 请求失败的步骤。按网络、认证、请求格式、上游响应四个方面排序，每项一句，并说明最先应收集的证据。'),
    ('结构化摘要', '请用三条要点总结：如何把一项复杂工程任务拆分为可验证的步骤。每条不超过 30 个汉字，不要使用表格。'),
    ('中文问答', '请用中文解释为什么客户端超时不一定代表上游服务故障。给出一个简短例子，并说明日志中应重点查看哪些字段。'),
    ('工单信息抽取', '阅读下列工单摘要：用户在周一上午提交订单，支付成功后页面仍显示待付款，客服已确认未重复扣款。请提取时间、现象、已知事实和下一步核查项，按四行中文输出；不得补充未提供的原因。'),
    ('用户向改写', '将下面的产品说明改写为面向普通用户的两段中文：系统会在请求失败后按固定间隔重试三次，并记录每次状态码。要求保留事实、避免技术缩写、每段不超过45个汉字，末尾给出一个简短标题。'),
    ('指标计算', '根据以下数据计算并解释结果：某服务一分钟收到240个请求，其中12个返回5xx，18个因客户端取消，其余成功。请给出成功率和服务端错误率，保留一位小数，并用两句话说明计算口径。'),
    ('发布风险评估', '请判断以下发布方案是否存在风险：先停掉旧版本全部实例，再启动新版本，健康检查失败时由人工回滚。列出三个最重要的风险及对应改进，每条包含“风险：”和“改进：”，不要假设额外基础设施。'),
    ('JSON结构化输出', '请把零散信息整理成 JSON，字段固定为 title、priority、owner、next_step：任务是修复登录超时；优先级高；负责人小林；先收集失败请求的时间范围和状态码。只输出合法 JSON，不要使用 Markdown 代码块。')
    ON CONFLICT(name) DO NOTHING`

const createAdminCredential = `
CREATE TABLE IF NOT EXISTS admin_credential (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    credential_hash TEXT NOT NULL,
    credential_version INTEGER NOT NULL CHECK (credential_version >= 1),
    rotated_at TEXT NOT NULL DEFAULT (datetime('now'))
);`

const createRequestLogs = `
CREATE TABLE IF NOT EXISTS request_logs (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at          TEXT NOT NULL DEFAULT (datetime('now')),
    method              TEXT NOT NULL,
    path                TEXT NOT NULL,
    downstream_token_id INTEGER REFERENCES api_tokens(id) ON DELETE SET NULL,
    downstream_token_name TEXT,
    -- 客户端地址，取自 X-Forwarded-For / X-Real-IP，都没有时以连接对端的地址
    -- 兜底。加这一列之前写入的行是 NULL。
    client_ip           TEXT,
    client_type         TEXT NOT NULL DEFAULT 'unknown',
    upstream_id         INTEGER REFERENCES upstreams(id) ON DELETE SET NULL,
    upstream_name       TEXT,
    model               TEXT,
    request_model       TEXT,
    upstream_model      TEXT,
    reasoning_effort    TEXT,
    response_reasoning_effort TEXT,
    stream              INTEGER NOT NULL DEFAULT 0,
    status_code         INTEGER,
    prompt_tokens       INTEGER,
    completion_tokens   INTEGER,
    total_tokens        INTEGER,
    prompt_cached_tokens INTEGER,
    cache_creation_tokens INTEGER,
    completion_reasoning_tokens INTEGER,
    duration_ms         INTEGER,
    first_token_ms      INTEGER,
    error               TEXT
);`

// 日志正文按内容存储（见 logbody 包）：快照元数据相同的只存一份，正文切成块，每
// 块也只存一份，每个日志行另有一条记录，写明哪些块组成哪份正文。

// 快照元数据：method、url 和请求头，或状态码和响应头。网关转发的请求大多就用
// 那么几套头，按行存时占了 11 MB，不同的值却只有 208 个。
const createLogMetas = `
CREATE TABLE IF NOT EXISTS log_metas (
    id    INTEGER PRIMARY KEY AUTOINCREMENT,
    hash  BLOB NOT NULL UNIQUE,
    size  INTEGER NOT NULL,
    codec INTEGER NOT NULL,
    data  BLOB NOT NULL
);`

// 正文块。没有外键指向这张表：一个块由多份正文共用，没有正文再列出的块由
// CollectLogChunks 删掉。AUTOINCREMENT 保证一个 id 不会再指向第二个块，回收时也
// 靠它区分哪些块是查找之后才存的。
const createLogChunks = `
CREATE TABLE IF NOT EXISTS log_chunks (
    id    INTEGER PRIMARY KEY AUTOINCREMENT,
    hash  BLOB NOT NULL UNIQUE,
    size  INTEGER NOT NULL CHECK (size BETWEEN 1 AND 65536),
    codec INTEGER NOT NULL,
    data  BLOB NOT NULL
);`

// 一个日志行的四份快照，存的是元数据 id，没有某份快照时为 NULL。这行随日志一起
// 保留、一起删除；bodies_cleared 标记正文已按保留条数清掉的行。
const createRequestLogSnapshots = `
CREATE TABLE IF NOT EXISTS request_log_snapshots (
    request_log_id INTEGER PRIMARY KEY
        REFERENCES request_logs(id) ON DELETE CASCADE,
    downstream_request_meta  INTEGER,
    upstream_request_meta    INTEGER,
    upstream_response_meta   INTEGER,
    downstream_response_meta INTEGER,
    bodies_cleared INTEGER NOT NULL DEFAULT 0
        CHECK (bodies_cleared IN (0, 1))
);`

// 一个日志行的正文，存成一条 logbody 记录。删掉这行就是清掉正文，它的块也随之
// 可以回收；以前是原地改写成更小的值，页会空出一半。
const createRequestLogBodies = `
CREATE TABLE IF NOT EXISTS request_log_bodies (
    request_log_id INTEGER PRIMARY KEY
        REFERENCES request_logs(id) ON DELETE CASCADE,
    record BLOB NOT NULL
);`

// 按 UTC 小时累计的请求数、失败数和 token 总量，与日志分开存，保留期清理不会把
// 它们清空。hour_start 是该小时第一秒的 unix 时间：1762257600 是 2025-11-04
// 12:00:00 UTC。
const createUsageHourly = `
CREATE TABLE usage_hourly (
    hour_start   INTEGER PRIMARY KEY,
    requests     INTEGER NOT NULL DEFAULT 0,
    errors       INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    cancelled    INTEGER NOT NULL DEFAULT 0
);`

// 用还在磁盘上的日志填充新建的 usage_hourly。失败的口径与概览相同，499 单独算作
// 取消。被重试取代的尝试只加 token，不加请求数。
const backfillUsageHourly = `
INSERT INTO usage_hourly (hour_start, requests, errors, cancelled, total_tokens)
SELECT CAST(strftime('%s', created_at) AS INTEGER) / 3600 * 3600 AS hour,
       SUM(CASE WHEN retried = 0 THEN 1 ELSE 0 END),
       SUM(CASE WHEN retried = 0 AND ` + failedRows + ` THEN 1 ELSE 0 END),
       SUM(CASE WHEN retried = 0 AND ` + cancelledRows + ` THEN 1 ELSE 0 END),
       COALESCE(SUM(total_tokens), 0)
FROM request_logs
WHERE strftime('%s', created_at) IS NOT NULL
GROUP BY hour`

const createAPITokens = `
CREATE TABLE IF NOT EXISTS api_tokens (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL UNIQUE,
    description TEXT NOT NULL DEFAULT '',
    token       TEXT NOT NULL UNIQUE,
    token_hash  TEXT NOT NULL,
    token_preview TEXT NOT NULL,
    -- 加密保存的令牌值，控制台靠它把已签发的凭证再交给管理员。允许为 NULL，也不
    -- 设 UNIQUE 约束，因为加这一列之前写入的行永远是 NULL：它们的值从未留存，也
    -- 无法从摘要还原。
    token_plain TEXT,
    enabled     INTEGER NOT NULL DEFAULT 1,
    -- NULL 表示令牌永不过期。格式与 created_at 相同，都是 'YYYY-MM-DD HH:MM:SS'
    -- 的 UTC 时间，鉴权时可以在 SQL 里直接与 datetime('now') 比较。
    expires_at  TEXT,
    -- 这个凭证累计消耗的 token。记在这里而不从 request_logs 汇总，因为日志会按
    -- 保留期清理，额度不能因为用量过期就恢复。
    used_tokens  INTEGER NOT NULL DEFAULT 0,
    -- NULL 表示没有上限。
    limit_tokens INTEGER,
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);`

// 分组限定下游令牌能用哪些渠道。
//
// 默认分组随建表写入并受保护：否则令牌所在的分组删掉后，它会悄无声息地什么渠道
// 都用不了，所以库里始终留着一个分组。
const createGroups = `
CREATE TABLE IF NOT EXISTS groups (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL UNIQUE,
    description TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);`

// DefaultGroupName 是所有渠道和令牌兜底归入的分组。
const DefaultGroupName = "default"

// 用 OR IGNORE，不指定冲突目标，因为两个唯一列都可能已被占用。以前只指定
// `name`，库里 id 1 若属于别的分组，就会改在主键上冲突，Init 失败，服务起不来，
// 也就没人能进去修。
const seedDefaultGroup = `INSERT OR IGNORE INTO groups (id, name, description)
    VALUES (1, 'default', '默认分组')`

// 一个渠道可以服务多个分组，所以归属关系用关联表。一个令牌只属于一个分组，直接
// 用 api_tokens 上的一列。
const createUpstreamGroups = `
CREATE TABLE IF NOT EXISTS upstream_groups (
    upstream_id INTEGER NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    group_id    INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    PRIMARY KEY (upstream_id, group_id)
);`

const createUpstreamGroupsIndex = `CREATE INDEX IF NOT EXISTS idx_upstream_groups_group
    ON upstream_groups(group_id, upstream_id);`

// 已有的渠道并入默认分组，升级后的库路由方式与没有分组时完全一样。
const backfillUpstreamGroups = `INSERT INTO upstream_groups (upstream_id, group_id)
    SELECT id, 1 FROM upstreams
    WHERE id NOT IN (SELECT upstream_id FROM upstream_groups)`

// 早于分组功能的令牌归入默认分组，之后由应用保证 NOT NULL。鉴权时遇到 NULL，也
// 按默认分组处理。
const backfillTokenGroups = `UPDATE api_tokens SET group_id = 1 WHERE group_id IS NULL`

// keepCountCheck 和 maxBytesCheck 是两个日志上限在 CHECK 约束里的写法，建表定义
// 用它们，判断一张表是否还带着更窄的旧上限时也用它们。
var (
	keepCountCheck = fmt.Sprintf("log_body_keep_count BETWEEN 1 AND %d", models.MaxLogBodyKeepCount)
	maxBytesCheck  = fmt.Sprintf("log_body_max_bytes BETWEEN 0 AND %d", models.MaxLogBodyMaxBytes)
)

// runtimeSettingsTable 用给定的表名定义设置表：Init 直接建它；
// widenRuntimeSettingsLimits 用另一个名字建，用来替换旧表，因为 SQLite 不能原地
// 修改约束。所有列都列在这里，包括旧库经 ensureColumn 补上的列。
func runtimeSettingsTable(name string) string {
	return `
CREATE TABLE IF NOT EXISTS ` + name + ` (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    log_body_keep_count INTEGER NOT NULL CHECK (` + keepCountCheck + `),
    log_retention_days INTEGER NOT NULL CHECK (log_retention_days BETWEEN 1 AND 3650),
    log_body_max_bytes INTEGER NOT NULL CHECK (` + maxBytesCheck + `),
    max_retries INTEGER NOT NULL DEFAULT 1 CHECK (max_retries BETWEEN 0 AND 5),
    same_upstream_retry_interval_ms INTEGER NOT NULL DEFAULT 1000 CHECK (same_upstream_retry_interval_ms BETWEEN 0 AND 60000),
    auto_weight_failure_penalty INTEGER NOT NULL DEFAULT 20 CHECK (auto_weight_failure_penalty BETWEEN 0 AND 100),
    auto_weight_success_increment INTEGER NOT NULL DEFAULT 5 CHECK (auto_weight_success_increment BETWEEN 0 AND 100),
    auto_weight_recovery_increment INTEGER NOT NULL DEFAULT 10 CHECK (auto_weight_recovery_increment BETWEEN 0 AND 100),
    auto_weight_recovery_interval_seconds INTEGER NOT NULL DEFAULT 60 CHECK (auto_weight_recovery_interval_seconds BETWEEN 1 AND 3600),
    proxy_enabled INTEGER NOT NULL DEFAULT 0 CHECK (proxy_enabled IN (0, 1)),
    proxy_url TEXT NOT NULL DEFAULT '',
    default_upstream_timeout_seconds INTEGER NOT NULL DEFAULT 0 CHECK (default_upstream_timeout_seconds BETWEEN 0 AND 3600),
    image_storage_max_mb INTEGER NOT NULL DEFAULT 10240 CHECK (image_storage_max_mb BETWEEN 0 AND 1048576),
    dashboard_multiplier REAL NOT NULL DEFAULT 1 CHECK (dashboard_multiplier > 0 AND dashboard_multiplier <= 1000),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);`
}

const seedRuntimeSettings = `INSERT INTO runtime_settings (id, log_body_keep_count, log_retention_days, log_body_max_bytes, revision) VALUES (1, 100, 30, 200000, 1) ON CONFLICT(id) DO NOTHING`
