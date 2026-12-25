package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/models"
)

const upstreamColumns = `id, name, base_url, api_key, model_names, model_prefixes,
    model_mappings, effort_mappings, priority, weight, auto_weight_enabled, enabled,
    archived, archived_prev_enabled,
    extra_headers, timeout_seconds, rate_limit, created_at, updated_at,
    (SELECT COUNT(*) FROM upstream_keys k WHERE k.upstream_id = upstreams.id),
    (SELECT COUNT(*) FROM upstream_keys k WHERE k.upstream_id = upstreams.id AND k.enabled = 1)`

// parseJSONArray 解码存着的列表，null 读作空列表：直接解码会得到 nil 切片，以前
// API 照样发成 null，控制台的渠道页因此崩溃。
func parseJSONArray(value string) ([]string, error) {
	parsed := []string{}
	if err := json.Unmarshal([]byte(value), &parsed); err != nil {
		return nil, apperr.JSON(err)
	}
	if parsed == nil {
		parsed = []string{}
	}
	return parsed, nil
}

// parseJSONMap 解码存着的映射，出于同样的原因把 null 读作空映射。
func parseJSONMap(value string) (map[string]string, error) {
	parsed := map[string]string{}
	if err := json.Unmarshal([]byte(value), &parsed); err != nil {
		return nil, apperr.JSON(err)
	}
	if parsed == nil {
		parsed = map[string]string{}
	}
	return parsed, nil
}

func scanUpstreamRow(row interface{ Scan(...any) error }) (models.UpstreamRow, error) {
	var upstream models.UpstreamRow
	var apiKey, rateLimit sql.NullString
	// effort_mappings 列有 NOT NULL 默认值，仍用 NullString 扫描：早于这个
	// 字段的 UPDATE 仍可能写入 NULL，直接扫描进 string 会让整条查询失败，而
	// 不只是那一个渠道。
	var effortMappings sql.NullString
	err := row.Scan(&upstream.ID, &upstream.Name, &upstream.BaseURL, &apiKey,
		&upstream.ModelNames, &upstream.ModelPrefixes, &upstream.ModelMappings,
		&effortMappings, &upstream.Priority, &upstream.Weight,
		&upstream.AutoWeightEnabled, &upstream.Enabled, &upstream.Archived,
		&upstream.ArchivedPrevEnabled, &upstream.ExtraHeaders,
		&upstream.TimeoutSeconds, &rateLimit, &upstream.CreatedAt, &upstream.UpdatedAt,
		&upstream.KeyCount, &upstream.EnabledKeyCount)
	if err != nil {
		return upstream, err
	}
	if upstream.ExtraHeaders, err = openSecret(upstream.ExtraHeaders); err != nil {
		return upstream, err
	}
	if apiKey.Valid {
		plain, err := openSecret(apiKey.String)
		if err != nil {
			return upstream, err
		}
		upstream.APIKey = &plain
	}
	if rateLimit.Valid && rateLimit.String != "" {
		upstream.RateLimit = &rateLimit.String
	}
	upstream.EffortMappings = "{}"
	if effortMappings.Valid && effortMappings.String != "" {
		upstream.EffortMappings = effortMappings.String
	}
	return upstream, nil
}

// RowToUpstreamOut 把一行转成 API 的形式，运行时健康字段先取中性的默认值，由
// 调用方填入实际值。
func RowToUpstreamOut(row *models.UpstreamRow) (models.UpstreamOut, error) {
	modelNames, err := parseJSONArray(row.ModelNames)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	modelPrefixes, err := parseJSONArray(row.ModelPrefixes)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	modelMappings, err := parseJSONMap(row.ModelMappings)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	effortMappings, err := parseJSONMap(row.EffortMappings)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	extraHeaders, err := parseJSONMap(row.ExtraHeaders)
	if err != nil {
		return models.UpstreamOut{}, err
	}

	out := models.UpstreamOut{
		ID:                 row.ID,
		Name:               row.Name,
		BaseURL:            row.BaseURL,
		APIKeySet:          row.KeyCount > 0,
		KeyCount:           row.KeyCount,
		EnabledKeyCount:    row.EnabledKeyCount,
		ModelNames:         modelNames,
		ModelPrefixes:      modelPrefixes,
		ModelMappings:      modelMappings,
		EffortMappings:     effortMappings,
		Priority:           row.Priority,
		Weight:             row.Weight,
		AutoWeightEnabled:  row.AutoWeightEnabled == 1,
		Enabled:            row.Enabled == 1,
		Archived:           row.Archived == 1,
		ExtraHeaders:       extraHeaders,
		TimeoutSeconds:     row.TimeoutSeconds,
		RateLimit:          row.RateLimit,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
		RuntimeHealthScore: 100,
		EffectiveWeight:    float64(row.Weight),
	}
	out.EnabledBeforeArchive = EnabledBeforeArchive(row)
	return out, nil
}

// EnabledBeforeArchive 返回取消归档时会恢复的启用状态，没归档时为 nil。
func EnabledBeforeArchive(row *models.UpstreamRow) *bool {
	if row.Archived != 1 {
		return nil
	}
	enabled := row.ArchivedPrevEnabled != nil && *row.ArchivedPrevEnabled == 1
	return &enabled
}

func queryUpstreamRows(ctx context.Context, db *sql.DB, query string, args ...any) ([]models.UpstreamRow, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	upstreams := []models.UpstreamRow{}
	for rows.Next() {
		upstream, err := scanUpstreamRow(rows)
		if err != nil {
			return nil, apperr.Database(err)
		}
		upstreams = append(upstreams, upstream)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return upstreams, nil
}

func ListUpstreams(ctx context.Context, db *sql.DB) ([]models.UpstreamOut, error) {
	rows, err := queryUpstreamRows(ctx, db,
		"SELECT "+upstreamColumns+" FROM upstreams ORDER BY priority DESC, id ASC")
	if err != nil {
		return nil, err
	}
	membership, err := UpstreamGroupMembership(ctx, db)
	if err != nil {
		return nil, err
	}

	upstreams := make([]models.UpstreamOut, 0, len(rows))
	for i := range rows {
		out, err := RowToUpstreamOut(&rows[i])
		if err != nil {
			return nil, err
		}
		out.GroupIDs = membership[out.ID]
		if out.GroupIDs == nil {
			out.GroupIDs = []int64{}
		}
		upstreams = append(upstreams, out)
	}
	return upstreams, nil
}

func ListEnabledUpstreams(ctx context.Context, db *sql.DB) ([]models.UpstreamRow, error) {
	// 归档的渠道不能参与路由，即使某条旧代码路径把 enabled 留成了 1。代理就从这
	// 条查询里选候选渠道。
	return queryUpstreamRows(ctx, db,
		"SELECT "+upstreamColumns+" FROM upstreams WHERE enabled = 1 AND archived = 0"+
			routableKeys+" ORDER BY priority DESC, id ASC")
}

// SetUpstreamArchived 让渠道退出路由，或者让它回来。
//
// 归档会停用渠道并记下原来的状态，所以原本就停用的渠道，取消归档后仍是停用。不
// 记的话，取消归档会启用它碰到的每个渠道，包括管理员另有原因停用的。
func SetUpstreamArchived(ctx context.Context, db *sql.DB, id int64, archived bool) (models.UpstreamOut, error) {
	if err := setArchived(ctx, db, id, archived); err != nil {
		return models.UpstreamOut{}, err
	}
	return reloadUpstreamOut(ctx, db, id)
}

// setArchived 是 SetUpstreamArchived 的写入部分，供已在事务里的调用方使用。
func setArchived(ctx context.Context, db Queryer, id int64, archived bool) error {
	// 每条语句只改还不在目标状态的行，重复执行什么都不做。否则归档两次会把已
	// 归档渠道的 enabled=0 记成原来的状态，对从未归档的渠道取消归档会把它停用。
	var query string
	if archived {
		query = `UPDATE upstreams
			SET archived = 1, enabled = 0, archived_prev_enabled = enabled,
				updated_at = datetime('now')
			WHERE id = ? AND archived = 0`
	} else {
		query = `UPDATE upstreams
			SET archived = 0, enabled = COALESCE(archived_prev_enabled, 0),
				archived_prev_enabled = NULL,
				updated_at = datetime('now')
			WHERE id = ? AND archived = 1`
	}
	if _, err := db.ExecContext(ctx, query, id); err != nil {
		return apperr.Database(err)
	}
	return nil
}

// GetUpstream 在没有这个 id 的行时返回 ok=false。
func GetUpstream(ctx context.Context, db Queryer, id int64) (models.UpstreamRow, bool, error) {
	row := db.QueryRowContext(ctx, "SELECT "+upstreamColumns+" FROM upstreams WHERE id = ?", id)
	upstream, err := scanUpstreamRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return upstream, false, nil
	}
	if err != nil {
		return upstream, false, apperr.Database(err)
	}
	return upstream, true, nil
}

func GetUpstreamByName(ctx context.Context, db *sql.DB, name string) (models.UpstreamRow, bool, error) {
	row := db.QueryRowContext(ctx, "SELECT "+upstreamColumns+" FROM upstreams WHERE name = ?", name)
	upstream, err := scanUpstreamRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return upstream, false, nil
	}
	if err != nil {
		return upstream, false, apperr.Database(err)
	}
	return upstream, true, nil
}

// encodedCollections 是一个渠道以 JSON 存储的各列，可直接绑定。
//
// 用结构体传递，不用一串同类型的返回值，因为它们全是 string：调用处弄反两个照样
// 能编译，渠道的请求头就悄悄存成了模型列表。
type encodedCollections struct {
	Names          string
	Prefixes       string
	ModelMappings  string
	EffortMappings string
	Headers        string
}

// encodeUpstreamCollections 序列化以 JSON 存储的各列。
func encodeUpstreamCollections(input *models.UpstreamIn) (encodedCollections, error) {
	encoded := encodedCollections{}
	encode := func(value any) (string, error) {
		marshaled, err := json.Marshal(value)
		if err != nil {
			return "", apperr.JSON(err)
		}
		return string(marshaled), nil
	}

	var err error
	if encoded.Names, err = encode(input.ModelNames); err != nil {
		return encoded, err
	}
	if encoded.Prefixes, err = encode(input.ModelPrefixes); err != nil {
		return encoded, err
	}
	if encoded.ModelMappings, err = encode(input.ModelMappings); err != nil {
		return encoded, err
	}
	if encoded.EffortMappings, err = encode(input.EffortMappings); err != nil {
		return encoded, err
	}
	encoded.Headers, err = encode(input.ExtraHeaders)
	if err == nil && hasHeaderSecrets(encoded.Headers) {
		encoded.Headers, err = sealSecret(encoded.Headers)
	}
	return encoded, err
}

func boolToInt64(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

// CreateUpstream 新建渠道，已有同名渠道时原地替换。配置、Key 和分组全部取自
// input。超时缺失时存 0，请求执行时再用服务的默认值。
func CreateUpstream(ctx context.Context, db *sql.DB, input *models.UpstreamIn) (models.UpstreamOut, error) {
	var timeout float64
	if input.TimeoutSeconds != nil {
		timeout = *input.TimeoutSeconds
	}
	encoded, err := encodeUpstreamCollections(input)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	rateLimit, err := input.NormalizedRateLimit()
	if err != nil {
		return models.UpstreamOut{}, apperr.BadRequest(err.Error())
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO upstreams
        (name, base_url, model_names, model_prefixes, model_mappings,
         effort_mappings, priority, weight, auto_weight_enabled, enabled,
         extra_headers, timeout_seconds, rate_limit, created_at, updated_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))
        ON CONFLICT (name) DO UPDATE SET
            base_url = excluded.base_url,
            model_names = excluded.model_names, model_prefixes = excluded.model_prefixes,
            model_mappings = excluded.model_mappings, effort_mappings = excluded.effort_mappings,
            priority = excluded.priority, weight = excluded.weight,
            auto_weight_enabled = excluded.auto_weight_enabled, enabled = excluded.enabled,
            extra_headers = excluded.extra_headers, timeout_seconds = excluded.timeout_seconds,
            rate_limit = excluded.rate_limit, archived = 0, archived_prev_enabled = NULL,
            updated_at = excluded.updated_at
        RETURNING id`,
		input.Name, input.BaseURL, encoded.Names, encoded.Prefixes,
		encoded.ModelMappings, encoded.EffortMappings, input.Priority, input.Weight,
		boolToInt64(input.AutoWeightEnabled), boolToInt64(input.Enabled),
		encoded.Headers, timeout, rateLimit).Scan(&id)
	if err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}

	// 分组归属与渠道一起提交，不会出现渠道存在却不属于任何分组、因而谁也
	// 用不了的情况。
	if err := ReplaceUpstreamGroups(ctx, tx, id, input.GroupIDs); err != nil {
		return models.UpstreamOut{}, err
	}
	if err := replaceUpstreamKeys(ctx, tx, id, createKeys(input)); err != nil {
		return models.UpstreamOut{}, err
	}

	// 导入的已归档渠道从不以未归档的状态出现，所以在插入和归档之间也不会参与路由。
	if input.Archived != nil && *input.Archived {
		if err := setArchived(ctx, tx, id, true); err != nil {
			return models.UpstreamOut{}, err
		}
	}

	// 在事务里回读，响应描述的就是这次调用建的渠道，而不是读取时已被并发编辑
	// 改过的样子。
	row, ok, err := GetUpstream(ctx, tx, id)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	if !ok {
		return models.UpstreamOut{}, apperr.Internal("upstream was not persisted")
	}
	out, err := RowToUpstreamOut(&row)
	if err != nil {
		return out, err
	}
	if out.GroupIDs, err = ListUpstreamGroupIDs(ctx, tx, id); err != nil {
		return out, err
	}

	if err := tx.Commit(); err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}
	return out, nil
}

// createKeys 返回新渠道的初始 Key 列表：给了 keys 就照用，否则把旧的单个
// api_key 当作唯一的一把。
func createKeys(input *models.UpstreamIn) []models.UpstreamKeyIn {
	if input.Keys != nil {
		return *input.Keys
	}
	if input.APIKey != nil {
		return []models.UpstreamKeyIn{{APIKey: *input.APIKey}}
	}
	return nil
}

func UpdateUpstream(ctx context.Context, db *sql.DB, id int64, input *models.UpstreamUpdate) (models.UpstreamOut, error) {
	encoded, err := encodeUpstreamCollections(&input.UpstreamIn)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	rateLimit, err := input.NormalizedRateLimit()
	if err != nil {
		return models.UpstreamOut{}, apperr.BadRequest(err.Error())
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}
	defer tx.Rollback()

	// 这次编辑没带的字段，在写回它们的事务里读取。以前在事务之前读，保存时可能
	// 带上已被另一次编辑换掉的值：表单没有提到 Key，却把先前读到的那把写了回去，
	// 刚清掉的 Key 就又回来了。
	existing, ok, err := GetUpstream(ctx, tx, id)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	if !ok {
		return models.UpstreamOut{}, apperr.NotFound(fmt.Sprintf("upstream %d not found", id))
	}

	timeout := existing.TimeoutSeconds
	if input.TimeoutSeconds != nil {
		timeout = *input.TimeoutSeconds
	}

	// 先取消归档，最终留下的才是下面写的 enabled，而不是取消归档恢复的那个。
	if input.Archived != nil && !*input.Archived {
		if err := setArchived(ctx, tx, id, false); err != nil {
			return models.UpstreamOut{}, err
		}
	}

	// 归档的渠道不管编辑里怎么写都保持停用，这是归档的保证；取消归档时恢复
	// 原来的状态。
	_, err = tx.ExecContext(ctx, `UPDATE upstreams
        SET name = ?, base_url = ?,
            model_names = ?, model_prefixes = ?, model_mappings = ?,
            effort_mappings = ?, priority = ?, weight = ?, auto_weight_enabled = ?,
            enabled = CASE WHEN archived = 1 THEN 0 ELSE ? END, extra_headers = ?,
            timeout_seconds = ?, rate_limit = ?, updated_at = datetime('now')
        WHERE id = ?`,
		input.Name, input.BaseURL, encoded.Names, encoded.Prefixes,
		encoded.ModelMappings, encoded.EffortMappings, input.Priority, input.Weight,
		boolToInt64(input.AutoWeightEnabled), boolToInt64(input.Enabled),
		encoded.Headers, timeout, rateLimit, id)
	if err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}
	if err := ReplaceUpstreamGroups(ctx, tx, id, input.GroupIDs); err != nil {
		return models.UpstreamOut{}, err
	}
	// 编辑里没提到 Key 时，Key 保持原样。
	switch {
	case input.ClearAPIKey:
		err = replaceUpstreamKeys(ctx, tx, id, nil)
	case input.Keys != nil:
		err = replaceUpstreamKeys(ctx, tx, id, *input.Keys)
	case input.APIKey != nil:
		err = setLegacyKey(ctx, tx, id, *input.APIKey)
	}
	if err != nil {
		return models.UpstreamOut{}, err
	}

	// 归档放在最后，记下的才是这次编辑写的 enabled。
	if input.Archived != nil && *input.Archived {
		if err := setArchived(ctx, tx, id, true); err != nil {
			return models.UpstreamOut{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}

	return reloadUpstreamOut(ctx, db, id)
}

func SetUpstreamEnabled(ctx context.Context, db *sql.DB, id int64, enabled bool) (models.UpstreamOut, error) {
	_, err := db.ExecContext(ctx,
		"UPDATE upstreams SET enabled = ?, updated_at = datetime('now') WHERE id = ?",
		boolToInt64(enabled), id)
	if err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}
	return reloadUpstreamOut(ctx, db, id)
}

func SetUpstreamPriority(ctx context.Context, db *sql.DB, id int64, priority int32) (models.UpstreamOut, error) {
	_, err := db.ExecContext(ctx,
		"UPDATE upstreams SET priority = ?, updated_at = datetime('now') WHERE id = ?",
		priority, id)
	if err != nil {
		return models.UpstreamOut{}, apperr.Database(err)
	}
	return reloadUpstreamOut(ctx, db, id)
}

func reloadUpstreamOut(ctx context.Context, db *sql.DB, id int64) (models.UpstreamOut, error) {
	row, ok, err := GetUpstream(ctx, db, id)
	if err != nil {
		return models.UpstreamOut{}, err
	}
	if !ok {
		return models.UpstreamOut{}, apperr.NotFound(fmt.Sprintf("upstream %d not found", id))
	}
	out, err := RowToUpstreamOut(&row)
	if err != nil {
		return out, err
	}
	out.GroupIDs, err = ListUpstreamGroupIDs(ctx, db, id)
	return out, err
}

func DeleteUpstream(ctx context.Context, db *sql.DB, id int64) (bool, error) {
	// 调用方离开也要做完：以前若停在分批解除日志关联与删除渠道之间，渠道还在，
	// 历史却已断开一部分。
	ctx = context.WithoutCancel(ctx)
	if err := detachLogs(ctx, db, "upstream_id", id); err != nil {
		return false, err
	}
	return execAffectsAny(ctx, db, "DELETE FROM upstreams WHERE id = ?", id)
}
