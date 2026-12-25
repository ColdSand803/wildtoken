package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// normalizeModelMatch 去掉模型名首尾的空白，并转成小写。
func normalizeModelMatch(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

type parsedModelName struct {
	original   string
	normalized string
}

type parsedModelMapping struct {
	keyNormalized string
	value         *string
}

// parsedUpstream 缓存一行渠道记录解码后的模型字段，转发的热路径不用反复解析 JSON。
type parsedUpstream struct {
	row           models.UpstreamRow
	modelNames    []parsedModelName
	modelPrefixes []string
	modelMappings []parsedModelMapping
	// groupIDs 是这个渠道服务的分组。令牌只能用到与它同分组的渠道。
	groupIDs map[int64]bool
	// keys 是这个渠道启用的 Key，按轮换顺序排列；一把都没有，就靠请求头认证。
	keys []models.UpstreamKey
}

func newParsedUpstream(row models.UpstreamRow, groupIDs []int64) *parsedUpstream {
	upstream := &parsedUpstream{row: row, groupIDs: make(map[int64]bool, len(groupIDs))}
	for _, groupID := range groupIDs {
		upstream.groupIDs[groupID] = true
	}

	var names []string
	if err := json.Unmarshal([]byte(row.ModelNames), &names); err == nil {
		for _, original := range names {
			upstream.modelNames = append(upstream.modelNames, parsedModelName{
				original:   original,
				normalized: normalizeModelMatch(original),
			})
		}
	}

	var prefixes []string
	if err := json.Unmarshal([]byte(row.ModelPrefixes), &prefixes); err == nil {
		for _, prefix := range prefixes {
			upstream.modelPrefixes = append(upstream.modelPrefixes, normalizeModelMatch(prefix))
		}
	}

	// 映射的值不是字符串时，只留键、不设目标：写坏的条目仍按精确匹配计分，但
	// 不会把错误的名字转发出去。
	var mappings map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row.ModelMappings), &mappings); err == nil {
		keys := make([]string, 0, len(mappings))
		for key := range mappings {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			mapping := parsedModelMapping{keyNormalized: normalizeModelMatch(key)}
			var target string
			if err := json.Unmarshal(mappings[key], &target); err == nil {
				mapping.value = &target
			}
			upstream.modelMappings = append(upstream.modelMappings, mapping)
		}
	}

	return upstream
}

// routingSnapshot 是所有已启用上游的不可变视图。
type routingSnapshot struct {
	upstreams []*parsedUpstream
	byID      map[int64]*parsedUpstream
	byName    map[string]*parsedUpstream
}

func newRoutingSnapshot(rows []models.UpstreamRow, membership map[int64][]int64,
	keys map[int64][]models.UpstreamKey) *routingSnapshot {
	snapshot := &routingSnapshot{
		byID:   make(map[int64]*parsedUpstream, len(rows)),
		byName: make(map[string]*parsedUpstream, len(rows)),
	}
	for _, row := range rows {
		if row.Enabled != 1 {
			continue
		}
		upstream := newParsedUpstream(row, membership[row.ID])
		upstream.keys = keys[row.ID]
		snapshot.upstreams = append(snapshot.upstreams, upstream)
		snapshot.byID[row.ID] = upstream
		snapshot.byName[row.Name] = upstream
	}
	return snapshot
}

// RoutingCache 保存已启用上游解析后的快照。
//
// 缓存的是解析好的模型字段，转发的热路径不用每个请求都查 SQLite、重新解析 JSON。
// 管理端改动上游会使它失效，下一个转发请求再从 SQLite 加载。
type RoutingCache struct {
	mu       sync.RWMutex
	value    *routingSnapshot
	revision atomic.Uint64
}

func NewRoutingCache() *RoutingCache { return &RoutingCache{} }

func (c *RoutingCache) get() *routingSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.value
}

// Invalidate 先递增版本号，再丢掉快照，这样已经开始的加载就没法发布早于这次
// 调用的数据。
//
// 先动版本号是有意的：加载方发布前会比对它，版本号变了，在途的加载才会放弃。
func (c *RoutingCache) Invalidate() {
	c.revision.Add(1)
	c.mu.Lock()
	c.value = nil
	c.mu.Unlock()
}

func (c *RoutingCache) getOrLoad(ctx context.Context, database *sql.DB) (*routingSnapshot, error) {
	for {
		if snapshot := c.get(); snapshot != nil {
			return snapshot, nil
		}

		observedRevision := c.revision.Load()
		rows, err := db.ListEnabledUpstreams(ctx, database)
		if err != nil {
			return nil, err
		}
		membership, err := db.UpstreamGroupMembership(ctx, database)
		if err != nil {
			return nil, err
		}
		keys, err := db.ListEnabledUpstreamKeys(ctx, database)
		if err != nil {
			return nil, err
		}
		loaded := newRoutingSnapshot(rows, membership, keys)

		c.mu.Lock()
		if c.value != nil {
			snapshot := c.value
			c.mu.Unlock()
			return snapshot, nil
		}
		if c.revision.Load() == observedRevision {
			c.value = loaded
			c.mu.Unlock()
			return loaded, nil
		}
		c.mu.Unlock()
	}
}

func (c *RoutingCache) isCached() bool { return c.get() != nil }

// modelMatchScore 给渠道对模型的匹配程度打分：
//
//   - 2：model_mappings 或 model_names 精确匹配
//   - 1：model_prefixes 前缀匹配
//   - 0：不匹配
//
// 列出的名字只是以请求的名字开头或结尾，不算匹配。以前算：请求 gpt-4o 会送到只
// 列了 gpt-4o-mini 的渠道，模型名也随之改写；从列了 gpt-4o 的渠道故障切换时，
// 同样会落到那里。
func modelMatchScore(upstream *parsedUpstream, model *string) int32 {
	if model == nil {
		return 0
	}
	request := normalizeModelMatch(*model)

	for _, mapping := range upstream.modelMappings {
		if mapping.keyNormalized == request {
			return 2
		}
	}
	for _, name := range upstream.modelNames {
		if name.normalized == request {
			return 2
		}
	}
	for _, prefix := range upstream.modelPrefixes {
		if strings.HasPrefix(request, prefix) {
			return 1
		}
	}
	return 0
}

func matchesModel(upstream *parsedUpstream, model *string) bool {
	return model == nil || modelMatchScore(upstream, model) > 0
}

// selectForwardModel 决定发给上游的模型名。
//
//  1. 有精确匹配的映射键，返回映射到的值。
//  2. 否则，model_names 里有与请求相同的名字，就用渠道的写法。
//  3. 都没有，原样转发请求里的模型名。
func selectForwardModel(upstream *parsedUpstream, requestedModel *string) *string {
	if requestedModel == nil {
		return nil
	}
	request := normalizeModelMatch(*requestedModel)

	for _, mapping := range upstream.modelMappings {
		if mapping.keyNormalized == request && mapping.value != nil {
			value := *mapping.value
			return &value
		}
	}
	for _, name := range upstream.modelNames {
		if name.normalized == request {
			original := name.original
			return &original
		}
	}

	forwarded := *requestedModel
	return &forwarded
}

// Selection 包含选中的上游、要转发的模型名，以及每次尝试从中挑一把的 Key。
type Selection struct {
	Upstream     models.UpstreamRow
	ForwardModel *string
	Keys         []models.UpstreamKey
}

func newSelection(upstream *parsedUpstream, model *string) *Selection {
	return &Selection{
		Upstream:     upstream.row,
		ForwardModel: selectForwardModel(upstream, model),
		Keys:         upstream.keys,
	}
}

// SelectUpstream 选出处理请求的上游。
//
//  1. 用 `x-wildtoken-upstream` 请求头或 `upstream` 查询参数直接指定，值可以是
//     id 或名字。直接指定的上游仍要服务于调用方的分组，也要匹配模型。
//  2. 否则考虑所有启用的上游，先只留下服务于调用方分组的。这一步排在其他筛选
//     之前：某个模型在这个分组能用、在那个分组不能用，是分组本来的作用，不是
//     路由故障。
//  3. `exclude` 里的渠道当作停用，直接去掉：这个请求已经不能再用它们，例如限速
//     已满、每把 Key 都遭拒，重新选择时就落到其余渠道。
//  4. 候选渠道按模型匹配分筛选，只留最高分的。
//  5. 优先级层从高到低依次看，在第一个有效权重总和为正的层里，按权重随机选一个。
func SelectUpstream(
	ctx context.Context,
	database *sql.DB,
	cache *RoutingCache,
	autoWeight *AutoWeightManager,
	policy AutoWeightPolicy,
	upstreamSelector *string,
	model *string,
	groupID int64,
	exclude map[int64]bool,
) (*Selection, error) {
	snapshot, err := cache.getOrLoad(ctx, database)
	if err != nil {
		return nil, err
	}
	return selectFromSnapshot(snapshot, autoWeight, policy, upstreamSelector, model,
		groupID, exclude), nil
}

func selectFromSnapshot(
	snapshot *routingSnapshot,
	autoWeight *AutoWeightManager,
	policy AutoWeightPolicy,
	upstreamSelector *string,
	model *string,
	groupID int64,
	exclude map[int64]bool,
) *Selection {
	if upstreamSelector != nil {
		return selectDirect(snapshot, *upstreamSelector, model, groupID, exclude)
	}
	if len(snapshot.upstreams) == 0 {
		return nil
	}

	// 分组隔离放在模型匹配之前：令牌永远用不到分组以外的渠道；只有别的分组
	// 才有的模型，表现为「没有路由」，不会泄露那个渠道的存在。
	reachable := filterByGroup(snapshot.upstreams, groupID)
	// 排除放在模型打分之前，理由和停用的渠道一样：排除掉的精确匹配不能挡住还能
	// 路由的前缀匹配，否则跳过这个渠道的结果是「没有路由」，而不是故障切换。
	reachable = filterExcluded(reachable, exclude)
	if len(reachable) == 0 {
		return nil
	}

	candidates := filterByBestModelScore(reachable, model)
	if len(candidates) == 0 {
		return nil
	}

	return selectWeightedByPriority(candidates, autoWeight, policy, model)
}

// selectDirect 解析直接指定的渠道，可以是 id 或名字。
//
// 模型匹配和分组归属照样要检查：指定渠道只是路由提示，不能借它绕过令牌分组的
// 隔离。权重为零、健康分为零在这里都不拦，排除却照样生效：排除的是这个请求已经
// 不能再用的渠道。
func selectDirect(snapshot *routingSnapshot, selector string, model *string,
	groupID int64, exclude map[int64]bool) *Selection {
	if id, err := strconv.ParseInt(selector, 10, 64); err == nil {
		if upstream, ok := snapshot.byID[id]; ok && !exclude[id] &&
			upstream.servesGroup(groupID) && matchesModel(upstream, model) {
			return newSelection(upstream, model)
		}
	}
	if upstream, ok := snapshot.byName[selector]; ok && !exclude[upstream.row.ID] &&
		upstream.servesGroup(groupID) && matchesModel(upstream, model) {
		return newSelection(upstream, model)
	}
	return nil
}

// filterExcluded 去掉调用方为这个请求排除的渠道。
func filterExcluded(upstreams []*parsedUpstream, exclude map[int64]bool) []*parsedUpstream {
	if len(exclude) == 0 {
		return upstreams
	}
	kept := make([]*parsedUpstream, 0, len(upstreams))
	for _, upstream := range upstreams {
		if !exclude[upstream.row.ID] {
			kept = append(kept, upstream)
		}
	}
	return kept
}

// servesGroup 判断某个分组能否用到这个渠道。
func (u *parsedUpstream) servesGroup(groupID int64) bool {
	return u.groupIDs[groupID]
}

// filterByGroup 只留下分组能用到的渠道。
func filterByGroup(upstreams []*parsedUpstream, groupID int64) []*parsedUpstream {
	reachable := make([]*parsedUpstream, 0, len(upstreams))
	for _, upstream := range upstreams {
		if upstream.servesGroup(groupID) {
			reachable = append(reachable, upstream)
		}
	}
	return reachable
}

// filterByBestModelScore 只留下并列最高分的上游。
func filterByBestModelScore(upstreams []*parsedUpstream, model *string) []*parsedUpstream {
	if model == nil {
		return upstreams
	}

	var best int32
	scores := make([]int32, len(upstreams))
	for i, upstream := range upstreams {
		scores[i] = modelMatchScore(upstream, model)
		best = max(best, scores[i])
	}
	if best <= 0 {
		return nil
	}

	candidates := make([]*parsedUpstream, 0, len(upstreams))
	for i, upstream := range upstreams {
		if scores[i] == best {
			candidates = append(candidates, upstream)
		}
	}
	return candidates
}

// selectWeightedByPriority 从高到低逐个看优先级层，在第一个有可路由权重的层里按
// 权重随机选择。
func selectWeightedByPriority(
	candidates []*parsedUpstream,
	autoWeight *AutoWeightManager,
	policy AutoWeightPolicy,
	model *string,
) *Selection {
	byPriority := map[int32][]*parsedUpstream{}
	for _, candidate := range candidates {
		byPriority[candidate.row.Priority] = append(byPriority[candidate.row.Priority], candidate)
	}

	priorities := make([]int32, 0, len(byPriority))
	for priority := range byPriority {
		priorities = append(priorities, priority)
	}
	sort.Slice(priorities, func(i, j int) bool { return priorities[i] > priorities[j] })

	for _, priority := range priorities {
		var selectable []*parsedUpstream
		var weights []uint64
		var total uint64
		for _, candidate := range byPriority[priority] {
			snapshot := autoWeight.Snapshot(candidate.row.ID, candidate.row.Weight,
				candidate.row.AutoWeightEnabled == 1, policy)
			if snapshot.RoutingWeight > 0 {
				selectable = append(selectable, candidate)
				weights = append(weights, snapshot.RoutingWeight)
				total += snapshot.RoutingWeight
			}
		}
		if len(selectable) == 0 {
			continue
		}

		chosen := selectable[weightedIndex(weights, total)]
		return newSelection(chosen, model)
	}

	return nil
}

// weightedIndex 随机选一个下标，概率与权重成正比。
func weightedIndex(weights []uint64, total uint64) int {
	if total == 0 {
		return 0
	}
	target := rand.Uint64N(total)
	for i, weight := range weights {
		if target < weight {
			return i
		}
		target -= weight
	}
	return len(weights) - 1
}
