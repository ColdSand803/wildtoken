package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	_ "modernc.org/sqlite"

	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/config"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/metrics"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/proxy"
	"github.com/liguangsheng/wildtoken/internal/quota"
)

func upstreamTestState(t *testing.T) *appstate.State {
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

	settings := config.Default()
	return &appstate.State{
		DB:          database,
		Settings:    settings,
		AutoWeight:  proxy.NewAutoWeightManager(),
		Runtime:     appstate.NewSettingsStore(models.DefaultRuntimeSettings()),
		Metrics:     metrics.New(),
		ModelsCache: appstate.NewModelsListCache(),
		Routing:     proxy.NewRoutingCache(),
		Quotas:      quota.NewTracker(),
		StartedAt:   time.Now(),
	}
}

// getUpstreamDetail 调用渠道详情的处理函数，控制台的编辑表单读的就是它。
func getUpstreamDetail(t *testing.T, state *appstate.State, id int64) models.UpstreamDetailOut {
	t.Helper()
	router := chi.NewRouter()
	router.Get("/api/admin/upstreams/{id}", AdminGetUpstream(state))

	request := httptest.NewRequest(http.MethodGet,
		"/api/admin/upstreams/"+itoa(id), nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("detail returned %d: %s", recorder.Code, recorder.Body.String())
	}
	var detail models.UpstreamDetailOut
	if err := json.Unmarshal(recorder.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	return detail
}

func itoa(value int64) string {
	return string([]byte{byte('0' + value)})
}

// TestTheDetailResponseCarriesTheChannelsGroups 防止再出现编辑渠道就悄悄丢
// 分组的问题：编辑表单由这个响应填充，缺了分组列表会读成「没有分组」，表单上就
// 只剩默认分组。
func TestTheDetailResponseCarriesTheChannelsGroups(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()

	teamID, err := db.CreateGroup(ctx, state.DB, &models.GroupIn{Name: "team-a"})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}

	input := models.DefaultUpstreamIn()
	input.Name = "multi"
	input.BaseURL = "https://example.test"
	input.GroupIDs = []int64{models.DefaultGroupID, teamID.ID}
	created, err := db.CreateUpstream(ctx, state.DB, &input)
	if err != nil {
		t.Fatalf("create upstream: %v", err)
	}

	detail := getUpstreamDetail(t, state, created.ID)
	if len(detail.GroupIDs) != 2 {
		t.Fatalf("detail group_ids = %v, want both groups", detail.GroupIDs)
	}

	// 列表和详情必须一致，否则控制台显示的是一套，保存的是另一套。
	listed, err := db.ListUpstreams(ctx, state.DB)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var listedIDs []int64
	for _, upstream := range listed {
		if upstream.ID == created.ID {
			listedIDs = upstream.GroupIDs
		}
	}
	if len(listedIDs) != len(detail.GroupIDs) {
		t.Fatalf("list %v and detail %v disagree", listedIDs, detail.GroupIDs)
	}
	for i := range listedIDs {
		if listedIDs[i] != detail.GroupIDs[i] {
			t.Errorf("list %v and detail %v disagree", listedIDs, detail.GroupIDs)
		}
	}
}

// TestASingleGroupChannelKeepsItAfterAnEditRoundTrip 重走管理员当时的操作：打开
// 表单，不动分组，保存。
func TestASingleGroupChannelKeepsItAfterAnEditRoundTrip(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()

	group, err := db.CreateGroup(ctx, state.DB, &models.GroupIn{Name: "free"})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}

	input := models.DefaultUpstreamIn()
	input.Name = "scoped"
	input.BaseURL = "https://example.test"
	input.GroupIDs = []int64{group.ID}
	created, err := db.CreateUpstream(ctx, state.DB, &input)
	if err != nil {
		t.Fatalf("create upstream: %v", err)
	}

	// 表单由详情响应填充。
	detail := getUpstreamDetail(t, state, created.ID)
	if len(detail.GroupIDs) != 1 || detail.GroupIDs[0] != group.ID {
		t.Fatalf("detail group_ids = %v, want [%d]", detail.GroupIDs, group.ID)
	}

	// 原样存回去，不能把渠道挪进默认分组。
	update := models.UpstreamUpdate{UpstreamIn: models.DefaultUpstreamIn()}
	update.Name = detail.Name
	update.BaseURL = detail.BaseURL
	update.GroupIDs = detail.GroupIDs
	saved, err := db.UpdateUpstream(ctx, state.DB, created.ID, &update)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(saved.GroupIDs) != 1 || saved.GroupIDs[0] != group.ID {
		t.Errorf("after save group_ids = %v, want [%d]", saved.GroupIDs, group.ID)
	}
}

// TestAChannelInNoGroupReportsAnEmptyListNotNull 保证控制台能区分「没有分组」和
// 「缺少这个字段」。
func TestAChannelInNoGroupReportsAnEmptyListNotNull(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()

	input := models.DefaultUpstreamIn()
	input.Name = "bare"
	input.BaseURL = "https://example.test"
	created, err := db.CreateUpstream(ctx, state.DB, &input)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 没选分组时，存储层会退回默认分组，所以直接删掉分组归属，造出一个分组
	// 都没有的情形。
	if _, err := state.DB.Exec(
		"DELETE FROM upstream_groups WHERE upstream_id = ?", created.ID); err != nil {
		t.Fatalf("clear membership: %v", err)
	}

	router := chi.NewRouter()
	router.Get("/api/admin/upstreams/{id}", AdminGetUpstream(state))
	request := httptest.NewRequest(http.MethodGet,
		"/api/admin/upstreams/"+itoa(created.ID), nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(raw["group_ids"]) != "[]" {
		t.Errorf("group_ids = %s, want []", raw["group_ids"])
	}
}

func TestTogglingAChannelRefusesABodyThatNamesNothing(t *testing.T) {
	state := upstreamTestState(t)
	input := models.DefaultUpstreamIn()
	input.Name = "primary"
	input.BaseURL = "https://api.example.com"
	created, err := db.CreateUpstream(context.Background(), state.DB, &input)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	router := chi.NewRouter()
	router.Patch("/api/admin/upstreams/{id}/enabled", AdminSetUpstreamEnabled(state))

	patch := func(body string) int {
		request := httptest.NewRequest(http.MethodPatch,
			"/api/admin/upstreams/"+itoa(created.ID)+"/enabled", strings.NewReader(body))
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder.Code
	}

	// 以前这个字段不是指针，没传就读成 false，解码又不严：空正文和拼错的键都
	// 成了「停用这个渠道」，而本意相反的调用方收不到任何提示。
	if status := patch(`{}`); status != http.StatusBadRequest {
		t.Errorf("an empty body got %d, want 400", status)
	}
	if status := patch(`{"enable":true}`); status != http.StatusBadRequest {
		t.Errorf("a misspelled field got %d, want 400", status)
	}

	row, found, reloadErr := db.GetUpstream(context.Background(), state.DB, created.ID)
	if reloadErr != nil || !found {
		t.Fatalf("reload: %v", reloadErr)
	}
	if row.Enabled != 1 {
		t.Error("a refused request disabled the channel anyway")
	}

	if status := patch(`{"enabled":false}`); status != http.StatusOK {
		t.Fatalf("a well-formed request got %d, want 200", status)
	}
}
