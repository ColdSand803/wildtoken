package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

func testPolicy() AutoWeightPolicy {
	settings := models.DefaultRuntimeSettings()
	return NewAutoWeightPolicy(&settings)
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { database.Close() })
	if err := db.Init(context.Background(), database); err != nil {
		t.Fatalf("init: %v", err)
	}
	return database
}

func insertUpstream(t *testing.T, database *sql.DB, name string, modelNames []string,
	priority int32, weight int64, autoWeightEnabled bool) {
	t.Helper()
	encoded, err := json.Marshal(modelNames)
	if err != nil {
		t.Fatalf("encode model names: %v", err)
	}
	enabled := int64(0)
	if autoWeightEnabled {
		enabled = 1
	}
	result, err := database.Exec(`INSERT INTO upstreams
        (name, base_url, model_names, model_prefixes, model_mappings,
         priority, weight, auto_weight_enabled, enabled, extra_headers, timeout_seconds)
        VALUES (?, 'https://example.test', ?, '[]', '{}', ?, ?, ?, 1, '{}', 300.0)`,
		name, string(encoded), priority, weight, enabled)
	if err != nil {
		t.Fatalf("insert upstream %s: %v", name, err)
	}

	// 存储层会把新渠道放进默认分组；这个辅助函数直接写表，得自己补上这一步，
	// 否则谁都到不了这个渠道。
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("upstream id: %v", err)
	}
	if _, err := database.Exec(
		"INSERT INTO upstream_groups (upstream_id, group_id) VALUES (?, ?)",
		id, models.DefaultGroupID); err != nil {
		t.Fatalf("join default group: %v", err)
	}
}

// selectWithFreshCache 沿用 Rust 版测试里的辅助函数：每次调用都新建缓存，每次
// 选择都从 SQLite 重新加载。
func selectWithFreshCache(t *testing.T, database *sql.DB, autoWeight *AutoWeightManager,
	selector, model *string) *Selection {
	t.Helper()
	selection, err := SelectUpstream(context.Background(), database, NewRoutingCache(),
		autoWeight, testPolicy(), selector, model, models.DefaultGroupID, nil)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	return selection
}

func ptr[T any](value T) *T { return &value }

func TestPoolSelectionRejectsOnlyEnabledChannelWhenModelDoesNotMatch(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "deepseek-only", []string{"DeepSeek-V4-Flash"}, 100, 100, true)

	if selection := selectWithFreshCache(t, database, NewAutoWeightManager(),
		nil, ptr("gpt-5.5")); selection != nil {
		t.Errorf("selected %q for an unmatched model", selection.Upstream.Name)
	}
}

func TestDirectSelectionCannotBypassModelMatching(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "deepseek-only", []string{"DeepSeek-V4-Flash"}, 100, 0, true)
	autoWeight := NewAutoWeightManager()

	if selection := selectWithFreshCache(t, database, autoWeight,
		ptr("deepseek-only"), ptr("gpt-5.5")); selection != nil {
		t.Error("direct selection by name bypassed model matching")
	}
	if selection := selectWithFreshCache(t, database, autoWeight,
		ptr("1"), ptr("gpt-5.5")); selection != nil {
		t.Error("direct selection by id bypassed model matching")
	}
}

func TestNumericDirectSelectionFallsBackToNameWhenIDDoesNotMatch(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "id-one", []string{"other-model"}, 100, 100, true)
	insertUpstream(t, database, "1", []string{"target-model"}, 100, 100, true)

	selection := selectWithFreshCache(t, database, NewAutoWeightManager(),
		ptr("1"), ptr("target-model"))
	if selection == nil || selection.Upstream.Name != "1" {
		t.Fatalf("selection = %+v, want the upstream named \"1\"", selection)
	}
}

func TestMatchingModelStillSelectsEnabledChannel(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "deepseek-only", []string{"DeepSeek-V4-Flash"}, 100, 100, true)

	selection := selectWithFreshCache(t, database, NewAutoWeightManager(),
		nil, ptr("DeepSeek-V4-Flash"))
	if selection == nil || selection.Upstream.Name != "deepseek-only" {
		t.Fatalf("selection = %+v, want deepseek-only", selection)
	}
	if selection.ForwardModel == nil || *selection.ForwardModel != "DeepSeek-V4-Flash" {
		t.Errorf("forward model = %v, want DeepSeek-V4-Flash", selection.ForwardModel)
	}
}

func TestRoutingCacheReusesSnapshotUntilInvalidated(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "cached", []string{"first-model"}, 100, 100, true)
	cache := NewRoutingCache()
	autoWeight := NewAutoWeightManager()

	selectVia := func(model string) *Selection {
		t.Helper()
		selection, err := SelectUpstream(context.Background(), database, cache,
			autoWeight, testPolicy(), nil, &model, models.DefaultGroupID, nil)
		if err != nil {
			t.Fatalf("select: %v", err)
		}
		return selection
	}

	if selection := selectVia("first-model"); selection == nil || selection.Upstream.Name != "cached" {
		t.Fatalf("first selection = %+v, want cached", selection)
	}
	if !cache.isCached() {
		t.Error("a successful load left the cache empty")
	}

	if _, err := database.Exec(
		`UPDATE upstreams SET model_names = '["second-model"]' WHERE name = 'cached'`); err != nil {
		t.Fatalf("update: %v", err)
	}

	// 缓存失效之前，快照仍按旧模型应答。
	if selection := selectVia("first-model"); selection == nil || selection.Upstream.Name != "cached" {
		t.Fatalf("stale selection = %+v, want the cached snapshot", selection)
	}

	cache.Invalidate()
	if selection := selectVia("first-model"); selection != nil {
		t.Error("the old model still matched after invalidation")
	}
	if selection := selectVia("second-model"); selection == nil || selection.Upstream.Name != "cached" {
		t.Fatalf("reloaded selection = %+v, want cached", selection)
	}
}

func TestSelectionSkipsExcludedChannels(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "first", []string{"model"}, 999, 100, true)
	insertUpstream(t, database, "second", []string{"model"}, 100, 100, true)

	// 排除优先级更高的渠道，就换到下一个候选渠道，隔着优先级层也一样。
	selection, err := SelectUpstream(context.Background(), database, NewRoutingCache(),
		NewAutoWeightManager(), testPolicy(), nil, ptr("model"), models.DefaultGroupID,
		map[int64]bool{1: true})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if selection == nil || selection.Upstream.Name != "second" {
		t.Fatalf("selection = %+v, want second", selection)
	}

	// 直接指定渠道也要遵守排除：调用方已经发现这个渠道的限速用满了，没有别的可选。
	selection, err = SelectUpstream(context.Background(), database, NewRoutingCache(),
		NewAutoWeightManager(), testPolicy(), ptr("first"), ptr("model"),
		models.DefaultGroupID, map[int64]bool{1: true})
	if err != nil {
		t.Fatalf("direct select: %v", err)
	}
	if selection != nil {
		t.Errorf("direct selection returned %q despite the exclusion", selection.Upstream.Name)
	}
}

func TestAnExcludedExactMatchDoesNotShadowAPrefixMatch(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "exact", []string{"gpt-test"}, 100, 100, true)
	insertUpstream(t, database, "prefix", nil, 100, 100, true)
	if _, err := database.Exec(
		`UPDATE upstreams SET model_prefixes = '["gpt-"]' WHERE name = 'prefix'`); err != nil {
		t.Fatalf("set prefixes: %v", err)
	}

	// 先排除，再给模型匹配打分：精确匹配的渠道排除后，前缀匹配的必须能路由到，
	// 不能变成「没有路由」。
	selection, err := SelectUpstream(context.Background(), database, NewRoutingCache(),
		NewAutoWeightManager(), testPolicy(), nil, ptr("gpt-test"), models.DefaultGroupID,
		map[int64]bool{1: true})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if selection == nil || selection.Upstream.Name != "prefix" {
		t.Fatalf("selection = %+v, want the prefix channel", selection)
	}
}

func TestHigherPriorityWinsEvenWithASmallerWeight(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "primary", []string{"model"}, 999, 1, true)
	insertUpstream(t, database, "fallback", []string{"model"}, 998, 10000, true)
	autoWeight := NewAutoWeightManager()

	for range 20 {
		selection := selectWithFreshCache(t, database, autoWeight, nil, ptr("model"))
		if selection == nil || selection.Upstream.Name != "primary" {
			t.Fatalf("selection = %+v, want primary every time", selection)
		}
	}
}

func TestZeroBaseWeightIsNeverSelectedFromAWeightedGroup(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "zero", []string{"model"}, 999, 0, true)
	insertUpstream(t, database, "active", []string{"model"}, 999, 1, true)
	autoWeight := NewAutoWeightManager()

	for range 20 {
		selection := selectWithFreshCache(t, database, autoWeight, nil, ptr("model"))
		if selection == nil || selection.Upstream.Name != "active" {
			t.Fatalf("selection = %+v, want active every time", selection)
		}
	}
}

func TestModelMatchScoreIsResolvedBeforePriority(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "prefix", nil, 999, 100, true)
	insertUpstream(t, database, "mapping", nil, 100, 100, true)
	if _, err := database.Exec(
		`UPDATE upstreams SET model_prefixes = '["gpt-"]' WHERE name = 'prefix'`); err != nil {
		t.Fatalf("set prefixes: %v", err)
	}
	if _, err := database.Exec(
		`UPDATE upstreams SET model_mappings = '{"gpt-test":"provider-model"}' WHERE name = 'mapping'`); err != nil {
		t.Fatalf("set mappings: %v", err)
	}

	selection := selectWithFreshCache(t, database, NewAutoWeightManager(), nil, ptr("gpt-test"))
	if selection == nil || selection.Upstream.Name != "mapping" {
		t.Fatalf("selection = %+v, want the exact mapping to beat the higher-priority prefix", selection)
	}
	if selection.ForwardModel == nil || *selection.ForwardModel != "provider-model" {
		t.Errorf("forward model = %v, want provider-model", selection.ForwardModel)
	}
}

func TestExactModelNameAndMappingTieBeforePriority(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "native", []string{"gpt-test"}, 999, 100, true)
	insertUpstream(t, database, "mapping", nil, 100, 100, true)
	if _, err := database.Exec(
		`UPDATE upstreams SET model_mappings = '{"gpt-test":"provider-model"}' WHERE name = 'mapping'`); err != nil {
		t.Fatalf("set mappings: %v", err)
	}

	for _, name := range []string{"native", "mapping"} {
		row, ok, err := db.GetUpstreamByName(context.Background(), database, name)
		if err != nil || !ok {
			t.Fatalf("load %s: %v (ok=%v)", name, err, ok)
		}
		if score := modelMatchScore(newParsedUpstream(row, []int64{models.DefaultGroupID}), ptr("gpt-test")); score != 2 {
			t.Errorf("%s scored %d, want 2", name, score)
		}
	}

	selection := selectWithFreshCache(t, database, NewAutoWeightManager(), nil, ptr("gpt-test"))
	if selection == nil || selection.Upstream.Name != "native" {
		t.Fatalf("selection = %+v, want priority to break the score tie", selection)
	}
	if selection.ForwardModel == nil || *selection.ForwardModel != "gpt-test" {
		t.Errorf("forward model = %v, want gpt-test", selection.ForwardModel)
	}
}

func TestZeroHealthPriorityGroupFallsBackToTheNextGroup(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "primary", []string{"model"}, 999, 100, true)
	insertUpstream(t, database, "fallback", []string{"model"}, 998, 100, true)
	autoWeight := NewAutoWeightManager()
	for range 5 {
		autoWeight.RecordFailure(1, true, testPolicy())
	}

	selection := selectWithFreshCache(t, database, autoWeight, nil, ptr("model"))
	if selection == nil || selection.Upstream.Name != "fallback" {
		t.Fatalf("selection = %+v, want fallback", selection)
	}
}

func TestDirectSelectionBypassesZeroWeightAndZeroHealth(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "direct", []string{"model"}, 999, 0, true)
	autoWeight := NewAutoWeightManager()
	for range 5 {
		autoWeight.RecordFailure(1, true, testPolicy())
	}

	if selection := selectWithFreshCache(t, database, autoWeight, nil, ptr("model")); selection != nil {
		t.Error("pool selection returned a zero-weight upstream")
	}
	selection := selectWithFreshCache(t, database, autoWeight, ptr("direct"), ptr("model"))
	if selection == nil || selection.Upstream.Name != "direct" {
		t.Fatalf("selection = %+v, want direct selection to bypass weight and health", selection)
	}
}

func TestFixedHealthAdjustmentsAndTimeRecoveryAreBounded(t *testing.T) {
	autoWeight := NewAutoWeightManager()
	policy := testPolicy()

	for range 5 {
		autoWeight.RecordFailure(7, true, policy)
	}
	if score := autoWeight.Snapshot(7, 100, true, policy).Score; score != 0 {
		t.Fatalf("score after five failures = %d, want 0 (floored)", score)
	}

	autoWeight.setLastAdjustedAt(7, time.Now().Add(-61*time.Second))
	if score := autoWeight.Snapshot(7, 100, true, policy).Score; score != 10 {
		t.Fatalf("score after one recovery interval = %d, want 10", score)
	}

	autoWeight.RecordSuccess(7, true, policy)
	if score := autoWeight.Snapshot(7, 100, true, policy).Score; score != 15 {
		t.Fatalf("score after a success = %d, want 15", score)
	}
}

func TestDisabledAutoWeightIgnoresHealthUpdates(t *testing.T) {
	autoWeight := NewAutoWeightManager()
	policy := testPolicy()
	for range 10 {
		autoWeight.RecordFailure(9, false, policy)
	}

	snapshot := autoWeight.Snapshot(9, 25, false, policy)
	if snapshot.Score != 100 {
		t.Errorf("score = %d, want 100", snapshot.Score)
	}
	if snapshot.RoutingWeight != 2500 {
		t.Errorf("routing weight = %d, want 2500", snapshot.RoutingWeight)
	}
}

func TestWeightedSelectionHonorsWeightRatios(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "heavy", []string{"model"}, 100, 900, true)
	insertUpstream(t, database, "light", []string{"model"}, 100, 100, true)
	cache := NewRoutingCache()
	autoWeight := NewAutoWeightManager()

	counts := map[string]int{}
	const runs = 4000
	for range runs {
		selection, err := SelectUpstream(context.Background(), database, cache,
			autoWeight, testPolicy(), nil, ptr("model"), models.DefaultGroupID, nil)
		if err != nil {
			t.Fatalf("select: %v", err)
		}
		counts[selection.Upstream.Name]++
	}

	// 按 9:1 抽 4000 次，结果离这两个边界都很远；范围放得够宽，不会因抽样波动
	// 偶尔失败。
	if counts["heavy"] < runs*80/100 || counts["heavy"] > runs*97/100 {
		t.Errorf("heavy won %d of %d draws, want roughly 90%%", counts["heavy"], runs)
	}
	if counts["light"] == 0 {
		t.Error("the light upstream was never selected")
	}
}

func TestExactModelNameWinsOverALongerCandidateListedFirst(t *testing.T) {
	// 以前转发名只扫一遍就定，前缀匹配和完全相等一样算数，结果取决于管理员列
	// 模型的顺序：在这个渠道请求 gpt-4o，转发的却是 gpt-4o-mini，调用方付的是大
	// 模型的钱，悄悄拿到的是小模型。
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", Enabled: 1, Weight: 100,
		ModelNames:    `["gpt-4o-mini","gpt-4o"]`,
		ModelPrefixes: "[]", ModelMappings: "{}", ExtraHeaders: "{}",
	}
	parsed := newParsedUpstream(upstream, []int64{models.DefaultGroupID})

	requested := "gpt-4o"
	forwarded := selectForwardModel(parsed, &requested)
	if forwarded == nil || *forwarded != "gpt-4o" {
		t.Fatalf("forwarded model = %v, want the exact match gpt-4o", forwarded)
	}
}

// 列出的名字只是以请求的名字开头或结尾，不算匹配。这样从列了该模型的渠道
// 故障切换时，得到的是没有路由，而不是名字相近的小模型。
func TestANearbyModelNameIsNoMatch(t *testing.T) {
	database := testDB(t)
	insertUpstream(t, database, "exact", []string{"gpt-4o"}, 100, 100, true)
	insertUpstream(t, database, "nearby", []string{"gpt-4o-mini", "openai/gpt-4o"}, 100, 100, true)

	selection, err := SelectUpstream(context.Background(), database, NewRoutingCache(),
		NewAutoWeightManager(), testPolicy(), nil, ptr("gpt-4o"), models.DefaultGroupID,
		map[int64]bool{1: true})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if selection != nil {
		t.Fatalf("with the exact channel excluded, %q served gpt-4o as %v",
			selection.Upstream.Name, *selection.ForwardModel)
	}

	if selection := selectWithFreshCache(t, database, NewAutoWeightManager(),
		ptr("nearby"), ptr("gpt-4o")); selection != nil {
		t.Errorf("direct selection served gpt-4o as %v", *selection.ForwardModel)
	}
}

func TestHeaderNamesAreCheckedAgainstTheTokenSet(t *testing.T) {
	for _, name := range []string{"x-tenant", "X-Tenant", "authorization", "a1", "x_y", "a.b"} {
		if !validHeaderName(name) {
			t.Errorf("validHeaderName(%q) = false, want it accepted", name)
		}
	}
	// 这些名字以前能通过校验并存进库，到写请求时才遭传输层拒绝：渠道的每个请求
	// 都失败，却看不出原因。
	for _, name := range []string{"", "x tenant", "x(tenant)", "x,tenant", "x@tenant",
		"x:tenant", "x\ttenant", "x\r\ntenant", "x{y}"} {
		if validHeaderName(name) {
			t.Errorf("validHeaderName(%q) = true, want it rejected", name)
		}
	}
}
