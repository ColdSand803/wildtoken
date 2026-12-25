package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// keyNameMaxLength 限制 Key 名称的长度，日志和控制台会显示这个名称。
const keyNameMaxLength = 100

// routableKeys 排除所有 Key 都停用的渠道，它们已经没法鉴权。一把 Key 都没有的
// 渠道照常参与路由，靠自己的请求头鉴权。
const routableKeys = ` AND (EXISTS (SELECT 1 FROM upstream_keys k WHERE k.upstream_id = upstreams.id AND k.enabled = 1)
      OR NOT EXISTS (SELECT 1 FROM upstream_keys k WHERE k.upstream_id = upstreams.id))`

// migrateUpstreamKeys 把每个渠道的单个 Key 转成它在 upstream_keys 里的第一条。
// 每次启动都运行，只处理有 Key 而没有条目的渠道，所以回滚后由没有这张表的旧版本
// 添加的渠道也能迁过来。
func migrateUpstreamKeys(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `INSERT INTO upstream_keys (upstream_id, name, api_key, enabled)
        SELECT id, '', api_key, 1 FROM upstreams
        WHERE api_key IS NOT NULL AND api_key <> ''
          AND NOT EXISTS (SELECT 1 FROM upstream_keys k WHERE k.upstream_id = upstreams.id)
        ORDER BY id`)
	return err
}

// ListEnabledUpstreamKeys 返回各渠道启用的 Key，已解密，按 id 排序，轮换就按
// 这个顺序。
func ListEnabledUpstreamKeys(ctx context.Context, db *sql.DB) (map[int64][]models.UpstreamKey, error) {
	keys, err := queryUpstreamKeys(ctx, db,
		"SELECT id, upstream_id, name, api_key, enabled FROM upstream_keys WHERE enabled = 1 ORDER BY upstream_id, id")
	if err != nil {
		return nil, err
	}
	byUpstream := map[int64][]models.UpstreamKey{}
	for _, key := range keys {
		byUpstream[key.UpstreamID] = append(byUpstream[key.UpstreamID], key)
	}
	return byUpstream, nil
}

// ListUpstreamKeys 列出一个渠道的 Key，不带 Key 的值。
func ListUpstreamKeys(ctx context.Context, db Queryer, upstreamID int64) ([]models.UpstreamKeyOut, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT id, name, enabled FROM upstream_keys WHERE upstream_id = ? ORDER BY id", upstreamID)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	keys := []models.UpstreamKeyOut{}
	for rows.Next() {
		var key models.UpstreamKeyOut
		if err := rows.Scan(&key.ID, &key.Name, &key.Enabled); err != nil {
			return nil, apperr.Database(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return keys, nil
}

// ListUpstreamKeyValues 返回一个渠道的全部 Key，已解密，不论是否启用；带 Key
// 导出时用它。
func ListUpstreamKeyValues(ctx context.Context, db Queryer, upstreamID int64) ([]models.UpstreamKey, error) {
	return queryUpstreamKeys(ctx, db,
		"SELECT id, upstream_id, name, api_key, enabled FROM upstream_keys WHERE upstream_id = ? ORDER BY id",
		upstreamID)
}

// GetUpstreamKey 返回渠道的一把 Key，已解密，不论是否启用；id 为 0 时取第一把。
// 渠道没有这把 Key 时 ok 为 false，它属于别的渠道也算没有。
func GetUpstreamKey(ctx context.Context, db Queryer, upstreamID, keyID int64) (models.UpstreamKey, bool, error) {
	query := "SELECT id, upstream_id, name, api_key, enabled FROM upstream_keys WHERE upstream_id = ?"
	args := []any{upstreamID}
	if keyID != 0 {
		query += " AND id = ?"
		args = append(args, keyID)
	}
	keys, err := queryUpstreamKeys(ctx, db, query+" ORDER BY id LIMIT 1", args...)
	if err != nil || len(keys) == 0 {
		return models.UpstreamKey{}, false, err
	}
	return keys[0], true, nil
}

// FirstEnabledUpstreamKey 返回渠道第一把启用的 Key，已解密。upstreams.api_key
// 存的就是它的副本，未指定 Key 的探测也用它鉴权。
func FirstEnabledUpstreamKey(ctx context.Context, db Queryer, upstreamID int64) (models.UpstreamKey, bool, error) {
	keys, err := queryUpstreamKeys(ctx, db, `SELECT id, upstream_id, name, api_key, enabled
        FROM upstream_keys WHERE upstream_id = ? AND enabled = 1 ORDER BY id LIMIT 1`, upstreamID)
	if err != nil || len(keys) == 0 {
		return models.UpstreamKey{}, false, err
	}
	return keys[0], true, nil
}

func queryUpstreamKeys(ctx context.Context, db Queryer, query string, args ...any) ([]models.UpstreamKey, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	var keys []models.UpstreamKey
	for rows.Next() {
		var key models.UpstreamKey
		var stored string
		if err := rows.Scan(&key.ID, &key.UpstreamID, &key.Name, &stored, &key.Enabled); err != nil {
			return nil, apperr.Database(err)
		}
		if key.APIKey, err = openSecret(stored); err != nil {
			return nil, apperr.Database(fmt.Errorf("key %d: %w", key.ID, err))
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return keys, nil
}

// replaceUpstreamKeys 把 keys 设为渠道的完整 Key 列表，与带来这份列表的写入在
// 同一个事务里执行：
//
//   - 列出的 id 保留对应的 Key，名称和启用状态按列表更新，给了新值才替换 Key 的值；
//   - id 为 0 时新增一把，除非它是空白，或与渠道保留的某把重复；
//   - 没列出的 Key 删除。
//
// 别的渠道的 id 一律拒绝，过时的表单就没法把 Key 挪到另一个渠道。
func replaceUpstreamKeys(ctx context.Context, tx Queryer, upstreamID int64, keys []models.UpstreamKeyIn) error {
	stored, err := queryUpstreamKeys(ctx, tx,
		"SELECT id, upstream_id, name, api_key, enabled FROM upstream_keys WHERE upstream_id = ?", upstreamID)
	if err != nil {
		return err
	}
	current := map[int64]models.UpstreamKey{}
	for _, key := range stored {
		current[key.ID] = key
	}

	listed := map[int64]bool{}
	for _, key := range keys {
		if utf8.RuneCountInString(strings.TrimSpace(key.Name)) > keyNameMaxLength {
			return apperr.BadRequest(fmt.Sprintf("a key name is longer than %d characters", keyNameMaxLength))
		}
		switch {
		case key.ID < 0:
			return apperr.BadRequest("key id must not be negative")
		case key.ID == 0:
			continue
		case current[key.ID].ID == 0:
			return apperr.BadRequest(fmt.Sprintf("key %d does not belong to this channel", key.ID))
		case listed[key.ID]:
			return apperr.BadRequest(fmt.Sprintf("key %d is listed twice", key.ID))
		}
		listed[key.ID] = true
	}

	for id := range current {
		if !listed[id] {
			if _, err := tx.ExecContext(ctx, "DELETE FROM upstream_keys WHERE id = ?", id); err != nil {
				return apperr.Database(err)
			}
		}
	}

	// 新 Key 若与保留的某把重复，只会让它多轮到一次。
	kept := map[string]bool{}
	for _, key := range keys {
		if key.ID != 0 {
			kept[keyValue(key, current[key.ID].APIKey)] = true
		}
	}

	for _, key := range keys {
		name := strings.TrimSpace(key.Name)
		enabled := boolToInt64(key.Enabled == nil || *key.Enabled)
		value := strings.TrimSpace(key.APIKey)

		if key.ID != 0 {
			if err := updateUpstreamKey(ctx, tx, key.ID, name, enabled, value); err != nil {
				return err
			}
			continue
		}
		if value == "" || kept[value] {
			continue
		}
		kept[value] = true
		sealed, err := sealSecret(value)
		if err != nil {
			return apperr.Internal("could not seal the API key")
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO upstream_keys (upstream_id, name, api_key, enabled) VALUES (?, ?, ?, ?)",
			upstreamID, name, sealed, enabled); err != nil {
			return apperr.Database(err)
		}
	}
	return syncKeyMirror(ctx, tx, upstreamID)
}

// keyValue 返回列出的 Key 最终的值：给了新值就用新值，否则用已存的。
func keyValue(key models.UpstreamKeyIn, stored string) string {
	if value := strings.TrimSpace(key.APIKey); value != "" {
		return value
	}
	return stored
}

func updateUpstreamKey(ctx context.Context, tx Queryer, id int64, name string, enabled int64, value string) error {
	query := "UPDATE upstream_keys SET name = ?, enabled = ?, updated_at = datetime('now')"
	args := []any{name, enabled}
	if value != "" {
		sealed, err := sealSecret(value)
		if err != nil {
			return apperr.Internal("could not seal the API key")
		}
		query += ", api_key = ?"
		args = append(args, sealed)
	}
	if _, err := tx.ExecContext(ctx, query+" WHERE id = ?", append(args, id)...); err != nil {
		return apperr.Database(err)
	}
	return nil
}

// setLegacyKey 是旧的单 Key 写法：替换渠道第一把 Key 的值，没有就新增一把。空白
// 值什么都不改，清空 Key 由 clear_api_key 负责。
func setLegacyKey(ctx context.Context, tx Queryer, upstreamID int64, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}

	var firstID int64
	err := tx.QueryRowContext(ctx,
		"SELECT id FROM upstream_keys WHERE upstream_id = ? ORDER BY id LIMIT 1", upstreamID).Scan(&firstID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return replaceUpstreamKeys(ctx, tx, upstreamID, []models.UpstreamKeyIn{{APIKey: value}})
	case err != nil:
		return apperr.Database(err)
	}

	sealed, err := sealSecret(value)
	if err != nil {
		return apperr.Internal("could not seal the API key")
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE upstream_keys SET api_key = ?, updated_at = datetime('now') WHERE id = ?",
		sealed, firstID); err != nil {
		return apperr.Database(err)
	}
	return syncKeyMirror(ctx, tx, upstreamID)
}

// syncKeyMirror 把第一把启用的 Key 复制到 upstreams.api_key，加密后的值原样
// 照抄；没有就清空这一列。
func syncKeyMirror(ctx context.Context, tx Queryer, upstreamID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE upstreams SET api_key =
        (SELECT api_key FROM upstream_keys WHERE upstream_id = ? AND enabled = 1 ORDER BY id LIMIT 1)
        WHERE id = ?`, upstreamID, upstreamID); err != nil {
		return apperr.Database(err)
	}
	return nil
}
