package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// ListGroups 返回所有分组及其计数。删除分组会让令牌失去归属时，控制台要靠这些
// 计数事先提醒。
func ListGroups(ctx context.Context, database *sql.DB) ([]models.Group, error) {
	rows, err := database.QueryContext(ctx, `SELECT g.id, g.name, g.description,
              g.created_at, g.updated_at,
              (SELECT COUNT(*) FROM upstream_groups ug WHERE ug.group_id = g.id),
              (SELECT COUNT(*) FROM api_tokens t WHERE t.group_id = g.id)
       FROM groups AS g ORDER BY g.id ASC`)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	groups := []models.Group{}
	for rows.Next() {
		var group models.Group
		if err := rows.Scan(&group.ID, &group.Name, &group.Description,
			&group.CreatedAt, &group.UpdatedAt,
			&group.UpstreamCount, &group.TokenCount); err != nil {
			return nil, apperr.Database(err)
		}
		group.IsDefault = group.ID == models.DefaultGroupID
		groups = append(groups, group)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return groups, nil
}

// GetGroup 读取一个分组，没有这个 id 时 ok=false。参数用 Queryer，先写再读回的
// 存取函数就能把两步放在同一个事务里。
func GetGroup(ctx context.Context, database Queryer, id int64) (models.Group, bool, error) {
	var group models.Group
	err := database.QueryRowContext(ctx, `SELECT id, name, description, created_at, updated_at
       FROM groups WHERE id = ?`, id).
		Scan(&group.ID, &group.Name, &group.Description, &group.CreatedAt, &group.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return group, false, nil
	}
	if err != nil {
		return group, false, apperr.Database(err)
	}
	group.IsDefault = group.ID == models.DefaultGroupID
	return group, true, nil
}

// CreateGroup 插入一个分组，返回新建的那一行。
//
// 读回与写入在同一个事务里，返回的就是这次插入的内容；否则等到读的时候，后来的
// 编辑可能已经改过它。这种写法由令牌的存取函数先定下，其余的也在照着改。
func CreateGroup(ctx context.Context, database *sql.DB, input *models.GroupIn) (models.Group, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return models.Group{}, apperr.Database(err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx,
		"INSERT INTO groups (name, description, created_at, updated_at) VALUES (?, ?, datetime('now'), datetime('now'))",
		strings.TrimSpace(input.Name), strings.TrimSpace(input.Description))
	if err != nil {
		return models.Group{}, apperr.Database(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return models.Group{}, apperr.Database(err)
	}
	group, ok, err := GetGroup(ctx, tx, id)
	if err != nil {
		return models.Group{}, err
	}
	if !ok {
		return models.Group{}, apperr.Internal("group was not persisted")
	}
	if err := tx.Commit(); err != nil {
		return models.Group{}, apperr.Database(err)
	}
	return group, nil
}

// EnsureGroups 返回各名称对应的分组 id，缺的就新建。
//
// 导入时按名称把渠道绑到分组：id 只在各自的实例里有效，"vip" 在导出的那边可能是
// 2，到了导入的这边，2 可能是别的分组。名称应当事先校验过。
func EnsureGroups(ctx context.Context, database *sql.DB, names []string) ([]int64, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer tx.Rollback()

	ids := make([]int64, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if _, err := tx.ExecContext(ctx, `INSERT INTO groups (name, created_at, updated_at)
            VALUES (?, datetime('now'), datetime('now')) ON CONFLICT (name) DO NOTHING`, name); err != nil {
			return nil, apperr.Database(err)
		}

		var id int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM groups WHERE name = ?", name).Scan(&id); err != nil {
			return nil, apperr.Database(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, apperr.Database(err)
	}
	return ids, nil
}

// UpdateGroup 给分组改名，没有这个 id 时 found=false。
func UpdateGroup(ctx context.Context, database *sql.DB, id int64, input *models.GroupIn) (models.Group, bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return models.Group{}, false, apperr.Database(err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx,
		"UPDATE groups SET name = ?, description = ?, updated_at = datetime('now') WHERE id = ?",
		strings.TrimSpace(input.Name), strings.TrimSpace(input.Description), id)
	if err != nil {
		return models.Group{}, false, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return models.Group{}, false, apperr.Database(err)
	}
	if affected == 0 {
		return models.Group{}, false, nil
	}
	group, ok, err := GetGroup(ctx, tx, id)
	if err != nil || !ok {
		return group, ok, err
	}
	if err := tx.Commit(); err != nil {
		return models.Group{}, false, apperr.Database(err)
	}
	return group, true, nil
}

// DeleteGroup 删除一个分组，原先归它的都移到默认分组。
//
// 令牌必须始终指向一个存在的分组，所以要移走，不能悬空。渠道也是同样的道理：
// 关联表的级联删除会缩小渠道服务的范围，只服务这一个分组的渠道就什么都不剩了。
// 它在控制台里仍是启用的，却没有令牌到得了，也没有任何地方说明原因。渠道的存取
// 函数保证渠道总属于某个分组，删除分组也不例外。
func DeleteGroup(ctx context.Context, database *sql.DB, id int64) (bool, error) {
	if id == models.DefaultGroupID {
		return false, apperr.BadRequest("the default group cannot be deleted")
	}

	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, apperr.Database(err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		"UPDATE api_tokens SET group_id = ?, updated_at = datetime('now') WHERE group_id = ?",
		models.DefaultGroupID, id); err != nil {
		return false, apperr.Database(err)
	}

	// 只剩这一个分组的渠道改归默认分组。赶在删除之前做，级联就只剩成员关系
	// 那一行要清。
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO upstream_groups (upstream_id, group_id)
         SELECT upstream_id, ? FROM upstream_groups
         WHERE group_id = ? AND upstream_id NOT IN (
             SELECT upstream_id FROM upstream_groups WHERE group_id <> ?
         )`,
		models.DefaultGroupID, id, id); err != nil {
		return false, apperr.Database(err)
	}

	result, err := tx.ExecContext(ctx, "DELETE FROM groups WHERE id = ?", id)
	if err != nil {
		return false, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, apperr.Database(err)
	}
	if affected == 0 {
		return false, nil
	}

	if err := tx.Commit(); err != nil {
		return false, apperr.Database(err)
	}
	return true, nil
}

// GroupExists 判断 id 是否真有对应的分组，让写入能拒绝 schema 自己约束不了的引用。
func GroupExists(ctx context.Context, database Queryer, id int64) (bool, error) {
	var count int64
	if err := database.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM groups WHERE id = ?", id).Scan(&count); err != nil {
		return false, apperr.Database(err)
	}
	return count == 1, nil
}

// ListUpstreamGroupIDs 返回一个渠道服务的分组。
func ListUpstreamGroupIDs(ctx context.Context, database Queryer, upstreamID int64) ([]int64, error) {
	rows, err := database.QueryContext(ctx,
		"SELECT group_id FROM upstream_groups WHERE upstream_id = ? ORDER BY group_id", upstreamID)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, apperr.Database(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return ids, nil
}

// UpstreamGroupMembership 用一次查询取出所有渠道的分组归属，路由快照和渠道列表
// 就不必每行各查一次。
func UpstreamGroupMembership(ctx context.Context, database *sql.DB) (map[int64][]int64, error) {
	rows, err := database.QueryContext(ctx,
		"SELECT upstream_id, group_id FROM upstream_groups ORDER BY upstream_id, group_id")
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	membership := map[int64][]int64{}
	for rows.Next() {
		var upstreamID, groupID int64
		if err := rows.Scan(&upstreamID, &groupID); err != nil {
			return nil, apperr.Database(err)
		}
		membership[upstreamID] = append(membership[upstreamID], groupID)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return membership, nil
}

// ReplaceUpstreamGroups 把渠道服务的分组设成给定的这些，不多不少。
//
// 一个都没选时退回默认分组：不在任何分组里的渠道谁也到不了，管理员保存表单绝不
// 是想要这个结果。
func ReplaceUpstreamGroups(ctx context.Context, tx *sql.Tx, upstreamID int64, groupIDs []int64) error {
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM upstream_groups WHERE upstream_id = ?", upstreamID); err != nil {
		return apperr.Database(err)
	}

	unique := map[int64]bool{}
	for _, groupID := range groupIDs {
		unique[groupID] = true
	}
	if len(unique) == 0 {
		unique[models.DefaultGroupID] = true
	}

	for groupID := range unique {
		exists, err := GroupExists(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if !exists {
			return apperr.BadRequest("group does not exist")
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO upstream_groups (upstream_id, group_id) VALUES (?, ?)",
			upstreamID, groupID); err != nil {
			return apperr.Database(err)
		}
	}
	return nil
}

// ListEnabledUpstreamsInGroup 返回一个分组能到达的已启用渠道。
//
// 这里也要有 archived = 0，理由和 ListEnabledUpstreams 一样：这个查询供路由
// 使用，归档的渠道不能借分组这条路又开始接请求。
func ListEnabledUpstreamsInGroup(ctx context.Context, database *sql.DB, groupID int64) ([]models.UpstreamRow, error) {
	return queryUpstreamRows(ctx, database,
		"SELECT "+upstreamColumns+` FROM upstreams
         WHERE enabled = 1 AND archived = 0
           AND id IN (SELECT upstream_id FROM upstream_groups WHERE group_id = ?)`+routableKeys+`
         ORDER BY priority DESC, id ASC`, groupID)
}
