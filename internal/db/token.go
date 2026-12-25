package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/models"
)

const tokenPreviewChars = 8

const (
	// apiTokenPrefix 沿用 OpenAI 式 Key 的惯例，下游客户端本来就认这种格式，能
	// 填那类 Key 的地方都能直接粘贴 wildtoken 的令牌。
	apiTokenPrefix      = "sk-"
	apiTokenRandomChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	apiTokenRandomLen   = 32
	// apiTokenRandomCutoff 取字符表长度的倍数中一个字节放得下的最大值，作用见
	// GenerateAPIToken。
	apiTokenRandomCutoff = byte(256 - 256%len(apiTokenRandomChars))
)

// tokenColumns 列出令牌行的所有列，顺序与 APITokenRow 的声明一致。
//
// token_plain 在这里折成空串，不把 NULL 带出去：开始存明文之前建的行没有可
// 还原的值，控制台把空串读作「无法复制」。
const tokenColumns = `t.id, t.name, t.description, t.token_preview,
    COALESCE(t.token_plain, ''), t.enabled,
    t.expires_at, t.created_at, t.updated_at,
    COALESCE(t.group_id, 1),
    COALESCE((SELECT g.name FROM groups g WHERE g.id = t.group_id), 'default'),
    COALESCE(t.used_tokens, 0), t.limit_tokens, t.rate_limit,
    COALESCE(t.allowed_models, '[]')`

// tokenFrom 是与 tokenColumns 配套的 FROM 子句。
const tokenFrom = " FROM api_tokens AS t"

// GenerateAPIToken 生成一个新的下游令牌。
//
// 随机部分用拒绝采样，不直接对每个字节取模：字符表有 62 个字符，256 不是它的
// 倍数，取模会让前八个字符出现得偏多，每个令牌的熵都少一点。落在最后一个整倍数
// 以上的字节直接丢弃，代价是约 3% 的抽取要重来。
func GenerateAPIToken() (string, error) {
	random := make([]byte, 0, apiTokenRandomLen)
	buffer := make([]byte, apiTokenRandomLen)
	for len(random) < apiTokenRandomLen {
		if _, err := rand.Read(buffer); err != nil {
			return "", apperr.Internal("could not generate an API token")
		}
		for _, b := range buffer {
			if b >= apiTokenRandomCutoff {
				continue
			}
			random = append(random, apiTokenRandomChars[int(b)%len(apiTokenRandomChars)])
			if len(random) == apiTokenRandomLen {
				break
			}
		}
	}
	return apiTokenPrefix + string(random), nil
}

// TokenDigest 是鉴权时比对的形式，也是唯一保证每个令牌行都有的形式。控制台有了
// 复制按钮之后签发的行，在 `token_plain` 里还留着明文，但请求路径上没有地方读它。
func TokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// TokenPreview 生成控制台显示的令牌提示，短令牌也不会整个露出来。
func TokenPreview(token string) string {
	runes := []rune(token)
	visible := len(runes) / 2
	if len(runes) > tokenPreviewChars {
		visible = tokenPreviewChars
	}
	// 短令牌的一半就是它的大部分：以前的规则会把九个字符的值露出八个。预览只是
	// 为了在列表里分清两个凭证，几个字符就够，所以短令牌最多露出四分之一。
	if quarter := len(runes) / 4; visible > quarter {
		visible = quarter
	}
	return string(runes[:visible]) + "…"
}

func scanTokenRow(row interface{ Scan(...any) error }) (models.APITokenRow, string, error) {
	var token models.APITokenRow
	var expiresAt sql.NullString
	var groupName string
	var limitTokens sql.NullInt64
	var rateLimit sql.NullString
	err := row.Scan(&token.ID, &token.Name, &token.Description, &token.TokenPreview,
		&token.Token, &token.Enabled, &expiresAt, &token.CreatedAt, &token.UpdatedAt,
		&token.GroupID, &groupName, &token.UsedTokens, &limitTokens, &rateLimit,
		&token.AllowedModels)
	if err != nil {
		return token, "", err
	}
	if token.Token, err = openSecret(token.Token); err != nil {
		return token, "", err
	}
	if expiresAt.Valid {
		token.ExpiresAt = &expiresAt.String
	}
	if limitTokens.Valid && limitTokens.Int64 > 0 {
		token.LimitTokens = &limitTokens.Int64
	}
	if rateLimit.Valid && rateLimit.String != "" {
		token.RateLimit = &rateLimit.String
	}
	return token, groupName, nil
}

func tokenOut(row models.APITokenRow, groupName string) models.APITokenOut {
	return models.APITokenOut{
		ID:            row.ID,
		Name:          row.Name,
		Description:   row.Description,
		TokenPreview:  row.TokenPreview,
		Token:         row.Token,
		Enabled:       row.Enabled == 1,
		ExpiresAt:     row.ExpiresAt,
		CreatedAt:     row.CreatedAt,
		UpdatedAt:     row.UpdatedAt,
		GroupID:       row.GroupID,
		GroupName:     groupName,
		Quota:         models.NewQuotaState(row.UsedTokens, row.LimitTokens),
		RateLimit:     row.RateLimit,
		AllowedModels: decodeAllowedModels(row.AllowedModels),
	}
}

// decodeAllowedModels 读取存着的数组。格式不对的值只可能来自绕过服务改库，按不
// 限制处理，与鉴权中间件的判断相同，所以控制台显示的就是代理实际执行的。
func decodeAllowedModels(raw string) []string {
	var allowed []string
	if err := json.Unmarshal([]byte(raw), &allowed); err != nil || allowed == nil {
		return []string{}
	}
	return allowed
}

// encodeAllowedModels 把规范化后的列表编码成存储形式。
func encodeAllowedModels(allowed []string) (string, error) {
	if allowed == nil {
		allowed = []string{}
	}
	encoded, err := json.Marshal(allowed)
	if err != nil {
		return "", apperr.Internal("could not encode allowed models")
	}
	return string(encoded), nil
}

// rejectPastExpiry 拒绝已经过去的到期时间。
//
// 按文本比较，不解析成时间点：expires_at 和 SQLite 的 datetime('now') 是同一种
// 定长 UTC 格式，所以结论与鉴权中间件里的 SQL 一致。这里若改成解析，就会留出
// 一个空档：控制台接受了代理已经当作过期的时间。
func rejectPastExpiry(expiresAt *string) error {
	if expiresAt == nil {
		return nil
	}
	if *expiresAt <= models.UTCNowTimestamp() {
		return apperr.BadRequest(
			"token expiry must be in the future; disable or delete the token to revoke it now")
	}
	return nil
}

// MigrateLegacyTokenStorage 在一个事务里把令牌表补齐到当前的列。
//
// 旧的 `token` 列保留，因为部署出去的库里已经有它的 NOT NULL/UNIQUE 约束。它的
// 值改写成与 `token_hash` 相同的 SHA-256 摘要，提交后这一列里没有任何可读的
// 内容，正因如此，控制台复制用的明文另放在 `token_plain`。借用 `token` 的话只能
// 撑到下次启动，下面的清理会再次用摘要覆盖它。
func MigrateLegacyTokenStorage(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	columns, err := tableColumns(ctx, tx, "api_tokens")
	if err != nil {
		return err
	}
	hasLegacyToken := columns["token"]
	hasTokenHash := columns["token_hash"]
	hasTokenPreview := columns["token_preview"]
	hasTokenPlain := columns["token_plain"]

	if !hasLegacyToken {
		return errors.New("api_tokens is missing its compatibility token column")
	}
	if !hasTokenHash {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE api_tokens ADD COLUMN token_hash TEXT"); err != nil {
			return err
		}
	}
	if !hasTokenPreview {
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE api_tokens ADD COLUMN token_preview TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	// 允许 NULL，不设默认值：已有的行没有明文可以回填，NULL 如实说明了这一点，
	// '' 则会读成空凭证。
	if !hasTokenPlain {
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE api_tokens ADD COLUMN token_plain TEXT"); err != nil {
			return err
		}
	}

	// 看的是有没有行需要修复，不是这一列是否刚加上。两者只在第一次迁移时一致：
	// 如果列已存在而行里没有摘要（手工加的列，或从残缺的副本恢复），以前走不到
	// 修复，每次启动都过不了下面的检查，没有出路。
	missingHashes, err := countMissingTokenHashes(ctx, tx)
	if err != nil {
		return err
	}
	if missingHashes != 0 {
		if err := hashLegacyPlaintextTokens(ctx, tx); err != nil {
			return err
		}
		if missingHashes, err = countMissingTokenHashes(ctx, tx); err != nil {
			return err
		}
	}
	if missingHashes != 0 {
		return errors.New("api_tokens contains rows without a token digest")
	}

	// 每次启动都清掉兼容列里的明文。有人绕过服务改过旧列的库，也由这一步修复。
	if _, err := tx.ExecContext(ctx,
		"UPDATE api_tokens SET token = token_hash WHERE token <> token_hash"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_token_hash ON api_tokens(token_hash)"); err != nil {
		return err
	}

	return tx.Commit()
}

func tableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx,
		fmt.Sprintf("SELECT name FROM pragma_table_info('%s') ORDER BY cid", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

// countMissingTokenHashes 返回还缺摘要的行数。
func countMissingTokenHashes(ctx context.Context, tx *sql.Tx) (int64, error) {
	var missing int64
	err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM api_tokens WHERE token_hash IS NULL").Scan(&missing)
	return missing, err
}

// hashLegacyPlaintextTokens 把每个明文值换成它的摘要，旧的 UNIQUE 列则填上不会
// 冲突的标记。
//
// 只有缺摘要的行里才是明文。迁移过的行，token 列存的已经是摘要，以前对它再取
// 一次摘要，这类令牌一下子全部失效。
func hashLegacyPlaintextTokens(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT id, token FROM api_tokens WHERE token_hash IS NULL ORDER BY id")
	if err != nil {
		return err
	}
	type legacyToken struct {
		id        int64
		plaintext string
	}
	var legacy []legacyToken
	for rows.Next() {
		var entry legacyToken
		if err := rows.Scan(&entry.id, &entry.plaintext); err != nil {
			rows.Close()
			return err
		}
		legacy = append(legacy, entry)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	markerPrefix, err := uniqueMarkerPrefix()
	if err != nil {
		return err
	}

	for _, entry := range legacy {
		_, err := tx.ExecContext(ctx,
			"UPDATE api_tokens SET token = ?, token_hash = ?, token_preview = ? WHERE id = ?",
			fmt.Sprintf("%s%d", markerPrefix, entry.id),
			TokenDigest(entry.plaintext), TokenPreview(entry.plaintext), entry.id)
		if err != nil {
			return err
		}
	}
	return nil
}

func uniqueMarkerPrefix() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return fmt.Sprintf("__wildtoken_token_migration_%s__",
		base64.RawURLEncoding.EncodeToString(bytes)), nil
}

func ListTokens(ctx context.Context, db *sql.DB) ([]models.APITokenOut, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT "+tokenColumns+tokenFrom+" ORDER BY t.id ASC")
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	tokens := []models.APITokenOut{}
	for rows.Next() {
		row, groupName, err := scanTokenRow(rows)
		if err != nil {
			return nil, apperr.Database(err)
		}
		tokens = append(tokens, tokenOut(row, groupName))
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return tokens, nil
}

// GetToken 在没有这个 id 的行时返回 ok=false。参数是 Queryer，编辑时可以在
// 自己的事务里读到即将改写的行。
func GetToken(ctx context.Context, db Queryer, id int64) (models.APITokenOut, bool, error) {
	row := db.QueryRowContext(ctx, "SELECT "+tokenColumns+tokenFrom+" WHERE t.id = ?", id)
	entry, groupName, err := scanTokenRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return models.APITokenOut{}, false, nil
	}
	if err != nil {
		return models.APITokenOut{}, false, apperr.Database(err)
	}
	return tokenOut(entry, groupName), true, nil
}

func CreateToken(ctx context.Context, db *sql.DB, input *models.APITokenIn) (models.APITokenCreatedOut, error) {
	if err := input.Validate(); err != nil {
		return models.APITokenCreatedOut{}, apperr.BadRequest(err.Error())
	}
	expiresAt, err := input.NormalizedExpiresAt()
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.BadRequest(err.Error())
	}
	if err := rejectPastExpiry(expiresAt); err != nil {
		return models.APITokenCreatedOut{}, err
	}

	tokenValue := ""
	if input.Token != nil {
		tokenValue = *input.Token
	} else {
		if tokenValue, err = GenerateAPIToken(); err != nil {
			return models.APITokenCreatedOut{}, err
		}
	}
	digest := TokenDigest(tokenValue)
	preview := TokenPreview(tokenValue)
	sealedToken, err := sealSecret(tokenValue)
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.Internal("could not seal the token")
	}

	limitTokens, err := input.ParsedLimit()
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.BadRequest(err.Error())
	}
	rateLimit, err := input.NormalizedRateLimit()
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.BadRequest(err.Error())
	}
	allowed, err := models.NormalizeAllowedModels(input.AllowedModels)
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.BadRequest(err.Error())
	}
	allowedModels, err := encodeAllowedModels(allowed)
	if err != nil {
		return models.APITokenCreatedOut{}, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.Database(err)
	}
	defer tx.Rollback()

	// 分组在写入引用的同一个事务里检查。api_tokens.group_id 没有外键，分组若在
	// 检查和插入之间删除，令牌就会指向不存在的分组，只有这个顺序能防住。那样的
	// 令牌能通过鉴权，却用不了任何渠道，控制台上也看不出原因。UpdateToken 原本
	// 就是这样读的。
	groupID, err := resolveTokenGroup(ctx, tx, input.GroupID)
	if err != nil {
		return models.APITokenCreatedOut{}, err
	}

	result, err := tx.ExecContext(ctx, `INSERT INTO api_tokens
        (name, description, token, token_hash, token_preview, token_plain, enabled, expires_at, group_id, limit_tokens, rate_limit, allowed_models, created_at, updated_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		trimSpace(input.Name), trimSpace(input.Description), digest, digest, preview,
		sealedToken, boolToInt64(input.Enabled), expiresAt, groupID, limitTokens, rateLimit,
		allowedModels)
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.Database(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return models.APITokenCreatedOut{}, apperr.Database(err)
	}

	// 在事务里回读，得到的就是这次插入的行；提交之后再读，可能读到后来的编辑，
	// 却当成这次的结果返回。
	created, ok, err := GetToken(ctx, tx, id)
	if err != nil {
		return models.APITokenCreatedOut{}, err
	}
	if !ok {
		return models.APITokenCreatedOut{}, apperr.Internal("token was not persisted")
	}

	if err := tx.Commit(); err != nil {
		return models.APITokenCreatedOut{}, apperr.Database(err)
	}

	return models.APITokenCreatedOut{
		ID:            created.ID,
		Name:          created.Name,
		Description:   created.Description,
		Token:         tokenValue,
		TokenPreview:  created.TokenPreview,
		Enabled:       created.Enabled,
		ExpiresAt:     created.ExpiresAt,
		CreatedAt:     created.CreatedAt,
		UpdatedAt:     created.UpdatedAt,
		GroupID:       created.GroupID,
		GroupName:     created.GroupName,
		Quota:         created.Quota,
		RateLimit:     created.RateLimit,
		AllowedModels: created.AllowedModels,
	}, nil
}

// resolveTokenGroup 校验请求指定的分组，没指定就用默认分组。
//
// 令牌必须始终指向一个存在的分组：没有分组就用不了任何渠道，看上去像路由出错，
// 而不是有意这样配置。
func resolveTokenGroup(ctx context.Context, db Queryer, requested *int64) (int64, error) {
	groupID := models.DefaultGroupID
	if requested != nil && *requested > 0 {
		groupID = *requested
	}
	exists, err := GroupExists(ctx, db, groupID)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, apperr.BadRequest("group does not exist")
	}
	return groupID, nil
}

// UpdateToken 应用控制台的编辑，载荷里带了新的令牌值时，连凭证本身一起替换。
//
// 从读出这一行到最后回读，都在一个事务里。原因在令牌值：判断某个值是否空闲、再
// 占用它，必须一步完成才可靠，不在事务里，中间就可能被另一次编辑抢走。写锁从
// BEGIN 起就持有（见 db.SQLiteTxLock），并发的编辑会先等待，再看到提交后的状态，
// 不会与这次形成竞态。
func UpdateToken(ctx context.Context, db *sql.DB, id int64, input *models.APITokenUpdateIn) (models.APITokenOut, error) {
	if err := input.Validate(); err != nil {
		return models.APITokenOut{}, apperr.BadRequest(err.Error())
	}
	expiresAt, err := input.NormalizedExpiresAt()
	if err != nil {
		return models.APITokenOut{}, apperr.BadRequest(err.Error())
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return models.APITokenOut{}, apperr.Database(err)
	}
	defer tx.Rollback()

	existing, ok, err := GetToken(ctx, tx, id)
	if err != nil {
		return models.APITokenOut{}, err
	}
	if !ok {
		return models.APITokenOut{}, apperr.NotFound("token not found")
	}

	// 只有改动过的到期时间才必须在将来。编辑已过期的令牌时，它过去的到期时间会
	// 原样传回来，若连这也拒绝，过期的令牌不续期就没法改名。
	if !equalOptionalString(expiresAt, existing.ExpiresAt) {
		if err := rejectPastExpiry(expiresAt); err != nil {
			return models.APITokenOut{}, err
		}
	}

	groupID, err := resolveTokenGroup(ctx, tx, input.GroupID)
	if err != nil {
		return models.APITokenOut{}, err
	}

	limitTokens, err := input.ParsedLimit()
	if err != nil {
		return models.APITokenOut{}, apperr.BadRequest(err.Error())
	}

	replacement, err := plannedTokenReplacement(ctx, tx, id, existing, input)
	if err != nil {
		return models.APITokenOut{}, err
	}

	rateLimit, err := input.NormalizedRateLimit()
	if err != nil {
		return models.APITokenOut{}, apperr.BadRequest(err.Error())
	}
	allowed, err := models.NormalizeAllowedModels(input.AllowedModels)
	if err != nil {
		return models.APITokenOut{}, apperr.BadRequest(err.Error())
	}
	allowedModels, err := encodeAllowedModels(allowed)
	if err != nil {
		return models.APITokenOut{}, err
	}

	query := `UPDATE api_tokens SET name = ?, description = ?, expires_at = ?,
        group_id = ?, limit_tokens = ?, rate_limit = ?, allowed_models = ?,
        updated_at = datetime('now')`
	args := []any{trimSpace(input.Name), trimSpace(input.Description),
		expiresAt, groupID, limitTokens, rateLimit, allowedModels}
	if input.Enabled != nil {
		query += ", enabled = ?"
		args = append(args, boolToInt64(*input.Enabled))
	}
	if replacement != "" {
		// 与 CreateToken 写的是同样四列，保持同步：旧的 `token` 列写摘要，因为
		// 启动时的迁移反正会用 token_hash 覆盖它。
		digest := TokenDigest(replacement)
		sealed, err := sealSecret(replacement)
		if err != nil {
			return models.APITokenOut{}, apperr.Internal("could not seal the token")
		}
		query += ", token = ?, token_hash = ?, token_preview = ?, token_plain = ?"
		args = append(args, digest, digest, TokenPreview(replacement), sealed)
	}
	query += " WHERE id = ?"
	args = append(args, id)

	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		// 事务挡住了另一次编辑趁隙占用，但最终仍以表的 UNIQUE 约束为准：名称也
		// 归它们管；经别的途径插入、这里看不到的值，也是与它们冲突。
		if IsUniqueViolation(err) {
			return models.APITokenOut{}, apperr.BadRequest("token name or value already exists")
		}
		return models.APITokenOut{}, apperr.Database(err)
	}

	// 在事务里回读，得到的就是这次编辑后的行；提交之后再读，可能读到下一次编辑，
	// 却当成这次的结果返回。
	updated, err := reloadToken(ctx, tx, id)
	if err != nil {
		return models.APITokenOut{}, err
	}
	if err := tx.Commit(); err != nil {
		return models.APITokenOut{}, apperr.Database(err)
	}
	return updated, nil
}

// plannedTokenReplacement 返回这次编辑要存入的凭证；沿用现有的则返回 ""。
//
// 控制台每次保存都会把令牌传回来，「没改」才是常态，不能当成编辑：重写这一行会
// 白白改动摘要，还会让令牌与自己的唯一索引冲突。真改了值，除了写入也不用另做
// 失效处理：鉴权每个请求都查 token_hash，前面没有缓存（见鉴权中间件里的查询），
// 事务一提交旧值就失效。
//
// 参数是 Queryer，因为下面的占用检查只有和随后的写入在同一个事务里才有意义。
func plannedTokenReplacement(ctx context.Context, db Queryer, id int64,
	existing models.APITokenOut, input *models.APITokenUpdateIn) (string, error) {
	// 值本身已在前面由 input.Validate 检查过，规则与创建时相同。
	requested := input.RequestedToken()
	if requested == "" || requested == existing.Token {
		return "", nil
	}

	// 按摘要匹配行，不按明文：开始存明文之前建的行没有明文，但那个值仍归它所有。
	// 排除本行，重新提交的值才不会与自己冲突。
	var taken int64
	err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM api_tokens WHERE token_hash = ? AND id <> ?",
		TokenDigest(requested), id).Scan(&taken)
	if err != nil {
		return "", apperr.Database(err)
	}
	if taken != 0 {
		return "", apperr.BadRequest("token value is already used by another token")
	}
	return requested, nil
}

func SetTokenEnabled(ctx context.Context, db *sql.DB, id int64, enabled bool) (models.APITokenOut, error) {
	_, err := db.ExecContext(ctx,
		"UPDATE api_tokens SET enabled = ?, updated_at = datetime('now') WHERE id = ?",
		boolToInt64(enabled), id)
	if err != nil {
		return models.APITokenOut{}, apperr.Database(err)
	}
	return reloadToken(ctx, db, id)
}

func reloadToken(ctx context.Context, db Queryer, id int64) (models.APITokenOut, error) {
	token, ok, err := GetToken(ctx, db, id)
	if err != nil {
		return models.APITokenOut{}, err
	}
	if !ok {
		return models.APITokenOut{}, apperr.NotFound("token not found")
	}
	return token, nil
}

func DeleteToken(ctx context.Context, db *sql.DB, id int64) (bool, error) {
	// 与 DeleteUpstream 一样，调用方离开也要做完。
	ctx = context.WithoutCancel(ctx)
	if err := detachLogs(ctx, db, "downstream_token_id", id); err != nil {
		return false, err
	}
	return execAffectsAny(ctx, db, "DELETE FROM api_tokens WHERE id = ?", id)
}

func equalOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// ResetTokenUsage 把令牌的累计用量清零，管理员不用重新签发，就能给同一个凭证
// 一份新的额度。
func ResetTokenUsage(ctx context.Context, db *sql.DB, id int64) (models.APITokenOut, error) {
	result, err := db.ExecContext(ctx,
		"UPDATE api_tokens SET used_tokens = 0, updated_at = datetime('now') WHERE id = ?", id)
	if err != nil {
		return models.APITokenOut{}, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return models.APITokenOut{}, apperr.Database(err)
	}
	if affected == 0 {
		return models.APITokenOut{}, apperr.NotFound("token not found")
	}
	return reloadToken(ctx, db, id)
}
