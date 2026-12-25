package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// adminCall 在能解析 {id} 的路由后面运行一个管理端处理函数。
func adminCall(t *testing.T, method, pattern, path string, handler http.HandlerFunc,
	body string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	router.Method(method, pattern, handler)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
	return recorder
}

// 导入文档没写的字段，取新建渠道时的默认值，不取零值。取零值的话，权重 0、
// 优先级 0、停用，模型列表还是 null，控制台渲染不出来。
func TestImportFillsWhatTheDocumentLeavesOut(t *testing.T) {
	state := upstreamTestState(t)
	response := adminCall(t, http.MethodPost, "/import", "/import", AdminImportUpstreams(state),
		`{"mode":"skip","channels":[{"name":"partial","base_url":"https://api.example.com"}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("import returned %d: %s", response.Code, response.Body.String())
	}

	row, found, err := db.GetUpstreamByName(context.Background(), state.DB, "partial")
	if err != nil || !found {
		t.Fatalf("imported channel: found=%v err=%v", found, err)
	}
	if row.Weight != 100 || row.Priority != 100 || row.Enabled != 1 || row.AutoWeightEnabled != 0 {
		t.Errorf("weight=%d priority=%d enabled=%d auto=%d, want the create defaults",
			row.Weight, row.Priority, row.Enabled, row.AutoWeightEnabled)
	}
	if row.ModelNames != "[]" || row.ModelPrefixes != "[]" || row.EffortMappings != "{}" {
		t.Errorf("collections stored as %s / %s / %s, want empty ones",
			row.ModelNames, row.ModelPrefixes, row.EffortMappings)
	}
	// 0 表示跟随服务默认值，以后默认值改了也跟着变。
	if row.TimeoutSeconds != 0 {
		t.Errorf("timeout = %v, want 0 for the service default", row.TimeoutSeconds)
	}
}

// 存储的名字去掉了首尾空白，查找时也要先去掉：原先用 " foo " 查不到已有的
// "foo"，插入时又和它冲突。
func TestImportFindsAnExistingChannelByItsTrimmedName(t *testing.T) {
	state := upstreamTestState(t)
	createChannel(t, state, "foo", "https://api.example.com", 100, nil)

	response := adminCall(t, http.MethodPost, "/import", "/import", AdminImportUpstreams(state),
		`{"mode":"skip","channels":[{"name":" foo ","base_url":"https://api.example.com"}]}`)
	var result models.ImportUpstreamsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Skipped != 1 || result.Failed != 0 {
		t.Errorf("result = %+v, want the padded name skipped as the existing channel", result)
	}
}

// 挪到请求头里的 Key 仍然是 Key。不含 Key 的导出要去掉这类头；拿它覆盖已有渠道
// 时，渠道原有的头要保留，就像保留它的 Key 一样。
func TestAnExportWithoutKeysLeavesCredentialHeadersOut(t *testing.T) {
	state := upstreamTestState(t)
	input := models.DefaultUpstreamIn()
	input.Name = "secretive"
	input.BaseURL = "https://api.example.com"
	input.ExtraHeaders = map[string]string{"X-Api-Key": "header-secret", "X-Region": "eu"}
	if _, err := db.CreateUpstream(context.Background(), state.DB, &input); err != nil {
		t.Fatal(err)
	}

	exported := adminCall(t, http.MethodPost, "/export", "/export", AdminExportUpstreams(state),
		`{"include_api_keys":false}`)
	if exported.Code != http.StatusOK {
		t.Fatalf("export returned %d: %s", exported.Code, exported.Body.String())
	}
	if strings.Contains(exported.Body.String(), "header-secret") {
		t.Fatalf("an export without keys carries a credential header: %s", exported.Body.String())
	}
	if !strings.Contains(exported.Body.String(), `"X-Region":"eu"`) {
		t.Errorf("an ordinary header was dropped too: %s", exported.Body.String())
	}

	var document struct {
		Channels json.RawMessage `json:"channels"`
	}
	if err := json.Unmarshal(exported.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	imported := adminCall(t, http.MethodPost, "/import", "/import", AdminImportUpstreams(state),
		`{"mode":"overwrite","channels":`+string(document.Channels)+`}`)
	if imported.Code != http.StatusOK {
		t.Fatalf("import returned %d: %s", imported.Code, imported.Body.String())
	}

	row, _, err := db.GetUpstreamByName(context.Background(), state.DB, "secretive")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(row.ExtraHeaders, "header-secret") {
		t.Errorf("overwriting from the keyless export removed the credential header: %s",
			row.ExtraHeaders)
	}
}

// 改成已有渠道的名字，会和那个渠道冲突。
func TestRenamingOntoATakenNameIsABadRequest(t *testing.T) {
	state := upstreamTestState(t)
	createChannel(t, state, "first", "https://api.example.com", 100, nil)
	createChannel(t, state, "second", "https://api.example.com", 100, nil)
	second, _, err := db.GetUpstreamByName(context.Background(), state.DB, "second")
	if err != nil {
		t.Fatal(err)
	}

	path := "/api/admin/upstreams/" + strconv.FormatInt(second.ID, 10)
	response := adminCall(t, http.MethodPut, "/api/admin/upstreams/{id}", path,
		AdminUpdateUpstream(state), updateBody(t, fullUpdate("first"), ""))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "already exists") {
		t.Errorf("rename onto a taken name returned %d, want 400: %s",
			response.Code, response.Body.String())
	}
}

// fullUpdate 带齐渠道更新的必填字段。控制台还会带上 keys 和 timeout_seconds。
func fullUpdate(name string) map[string]any {
	return map[string]any{
		"name": name, "base_url": "https://api.example.com",
		"model_names": []string{}, "model_prefixes": []string{},
		"model_mappings": map[string]string{}, "effort_mappings": map[string]string{},
		"priority": 100, "weight": 100, "auto_weight_enabled": true, "enabled": true,
		"extra_headers": map[string]string{}, "rate_limit": nil, "group_ids": []int64{},
	}
}

// updateBody 编码一次更新，去掉 without 指定的字段。
func updateBody(t *testing.T, fields map[string]any, without string) string {
	t.Helper()
	delete(fields, without)
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// PUT 会替换整个渠道。缺了字段就拒绝，不用默认值补：原先缺了 enabled，会把
// 停用的渠道重新启用。
func TestAnUpdateMissingAFieldIsRefused(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()
	input := models.DefaultUpstreamIn()
	input.Name = "off"
	input.BaseURL = "https://api.example.com"
	input.Enabled = false
	created, err := db.CreateUpstream(ctx, state.DB, &input)
	if err != nil {
		t.Fatal(err)
	}

	path := "/api/admin/upstreams/" + strconv.FormatInt(created.ID, 10)
	response := adminCall(t, http.MethodPut, "/api/admin/upstreams/{id}", path,
		AdminUpdateUpstream(state), updateBody(t, fullUpdate("off"), "enabled"))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "enabled") {
		t.Fatalf("returned %d, want 400 naming enabled: %s", response.Code, response.Body.String())
	}
	row, _, err := db.GetUpstream(ctx, state.DB, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Enabled != 0 {
		t.Error("the refused update switched the channel on")
	}

	// 缺失时自有含义的字段仍可不带：fullUpdate 里就没有 api_key、
	// timeout_seconds 和 clear_api_key。
	fields := fullUpdate("off")
	fields["enabled"] = false
	response = adminCall(t, http.MethodPut, "/api/admin/upstreams/{id}", path,
		AdminUpdateUpstream(state), updateBody(t, fields, ""))
	if response.Code != http.StatusOK {
		t.Errorf("an update without api_key or timeout returned %d: %s",
			response.Code, response.Body.String())
	}
}

// 探测发送 Key 的方式，要和代理处理同一协议时一样。原先以 Bearer 令牌发送，原生
// Anthropic 渠道明明能正常转发流量，测试却失败。
func TestAMessagesModelTestSendsTheKeyAsXAPIKey(t *testing.T) {
	state := proxyRateLimitState(t)
	received := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"content":[{"type":"text","text":"hi"}]}`))
	}))
	defer server.Close()

	key := "channel-key"
	input := models.DefaultUpstreamIn()
	input.Name = "anthropic"
	input.BaseURL = server.URL
	input.APIKey = &key
	created, err := db.CreateUpstream(context.Background(), state.DB, &input)
	if err != nil {
		t.Fatal(err)
	}

	path := "/api/admin/upstreams/" + strconv.FormatInt(created.ID, 10) + "/test-model"
	response := adminCall(t, http.MethodPost, "/api/admin/upstreams/{id}/test-model", path,
		AdminTestUpstreamModel(state),
		`{"model":"claude","protocol":"messages","prompt_template_id":0,"prompt":"hi"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("model test returned %d: %s", response.Code, response.Body.String())
	}

	headers := <-received
	if headers.Get("x-api-key") != key || headers.Get("authorization") != "" {
		t.Errorf("probe sent x-api-key=%q authorization=%q, want the key as x-api-key only",
			headers.Get("x-api-key"), headers.Get("authorization"))
	}
}

// 代理把存储的 0 读作「服务默认值」，探测也要这样读，不能当成只有一秒可用。
func TestAChannelWithoutItsOwnTimeoutIsProbedWithTheDefault(t *testing.T) {
	state := upstreamTestState(t)
	want := time.Duration(state.EffectiveUpstreamTimeoutSeconds() * float64(time.Second))
	if got := probeTimeout(state, 0); got != want {
		t.Errorf("probe timeout for 0 = %v, want the default %v", got, want)
	}
	if got := probeTimeout(state, 12); got != 12*time.Second {
		t.Errorf("probe timeout for 12 = %v, want 12s", got)
	}
}

// 预览用表单里填的超时去连接，范围和保存时的限制一样：原先填个极大的值会让
// Duration 溢出，一发出就超时。
func TestThePreviewRefusesAnOutOfRangeTimeout(t *testing.T) {
	state := upstreamTestState(t)
	response := adminCall(t, http.MethodPost, "/fetch-models", "/fetch-models",
		AdminFetchModelsPreview(state),
		`{"base_url":"https://api.example.com","timeout_seconds":1e12}`)
	if response.Code != http.StatusBadRequest {
		t.Errorf("returned %d, want 400: %s", response.Code, response.Body.String())
	}
}

// 分组按名字迁移。id 只是导出它的那个实例里的分组编号；原先按 id 绑定，渠道会落
// 进这边恰好占着该编号的分组，没有这个编号就直接失败。
func TestAnImportBindsGroupsByName(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()
	other, err := db.CreateGroup(ctx, state.DB, &models.GroupIn{Name: "other"})
	if err != nil {
		t.Fatal(err)
	}

	id := strconv.FormatInt(other.ID, 10)
	response := adminCall(t, http.MethodPost, "/import", "/import", AdminImportUpstreams(state),
		`{"mode":"skip","channels":[
            {"name":"vip-channel","base_url":"https://x","group_ids":[`+id+`],"group_names":["vip"]},
            {"name":"other-channel","base_url":"https://x","group_ids":[99],"group_names":["other"]}]}`)
	var result models.ImportUpstreamsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Created != 2 {
		t.Fatalf("import: %s", response.Body.String())
	}

	groups, err := db.ListGroups(ctx, state.DB)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int64{}
	for _, group := range groups {
		byName[group.Name] = group.ID
	}
	for channel, want := range map[string]int64{"vip-channel": byName["vip"], "other-channel": other.ID} {
		row, _, err := db.GetUpstreamByName(ctx, state.DB, channel)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := db.ListUpstreamGroupIDs(ctx, state.DB, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		if want == 0 || len(ids) != 1 || ids[0] != want {
			t.Errorf("%s serves %v, want [%d]", channel, ids, want)
		}
	}
}

// 导出要记录分组名和归档状态。原先不记归档状态，归档的渠道再导入就成了停用的渠道。
func TestAnExportCarriesGroupNamesAndTheArchive(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()
	vip, err := db.CreateGroup(ctx, state.DB, &models.GroupIn{Name: "vip"})
	if err != nil {
		t.Fatal(err)
	}
	input := models.DefaultUpstreamIn()
	input.Name = "parked"
	input.BaseURL = "https://x"
	input.GroupIDs = []int64{vip.ID}
	created, err := db.CreateUpstream(ctx, state.DB, &input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetUpstreamArchived(ctx, state.DB, created.ID, true); err != nil {
		t.Fatal(err)
	}

	response := adminCall(t, http.MethodPost, "/export", "/export", AdminExportUpstreams(state), `{}`)
	var document models.ExportUpstreamsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil || len(document.Channels) != 1 {
		t.Fatalf("export: %s", response.Body.String())
	}
	item := document.Channels[0]
	if len(item.GroupNames) != 1 || item.GroupNames[0] != "vip" {
		t.Errorf("group_names = %v, want [vip]", item.GroupNames)
	}
	if item.Archived == nil || !*item.Archived {
		t.Errorf("archived = %v, want true", item.Archived)
	}
}

// 归档状态随写入一起生效。文档没提归档时，已归档的渠道仍然归档，而且保持停用，
// 哪怕文档写着启用。
func TestAnImportRestoresTheArchive(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()
	importOne := func(mode, channel string) {
		t.Helper()
		response := adminCall(t, http.MethodPost, "/import", "/import", AdminImportUpstreams(state),
			`{"mode":"`+mode+`","channels":[`+channel+`]}`)
		var result models.ImportUpstreamsResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Failed != 0 {
			t.Fatalf("import %s: %s", channel, response.Body.String())
		}
	}
	stored := func() (archived, enabled int64) {
		t.Helper()
		row, _, err := db.GetUpstreamByName(ctx, state.DB, "c")
		if err != nil {
			t.Fatal(err)
		}
		return row.Archived, row.Enabled
	}

	importOne("skip", `{"name":"c","base_url":"https://x","enabled":false,"archived":true}`)
	if archived, enabled := stored(); archived != 1 || enabled != 0 {
		t.Errorf("created: archived=%d enabled=%d, want 1 0", archived, enabled)
	}

	importOne("overwrite", `{"name":"c","base_url":"https://x","enabled":true}`)
	if archived, enabled := stored(); archived != 1 || enabled != 0 {
		t.Errorf("no archived field: archived=%d enabled=%d, want 1 0", archived, enabled)
	}

	importOne("overwrite", `{"name":"c","base_url":"https://x","enabled":true,"archived":false}`)
	if archived, enabled := stored(); archived != 0 || enabled != 1 {
		t.Errorf("archived false: archived=%d enabled=%d, want 0 1", archived, enabled)
	}
}

// 覆盖 Accept-Encoding 的配置，保存时就要拒绝：网关必须读到未压缩的响应。
func TestAnAcceptEncodingOverrideIsRefusedWhenSaved(t *testing.T) {
	if err := validateOverrides(map[string]string{"Accept-Encoding": "gzip"}); err == nil {
		t.Error("an Accept-Encoding override was accepted")
	}
	if err := validateOverrides(map[string]string{"X-Region": "eu"}); err != nil {
		t.Errorf("an ordinary override was refused: %v", err)
	}
}

// 早先存了 Accept-Encoding 覆盖的渠道转发正常，控制台也要打得开、探测得了，管理员
// 才能去掉这一项。以前详情接口直接回 400，编辑表单打不开。
func TestAStoredAcceptEncodingOverrideLeavesTheChannelEditable(t *testing.T) {
	state := proxyRateLimitState(t)
	received := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
	}))
	defer server.Close()

	overrides := map[string]string{"Accept-Encoding": "br", "X-Region": "eu"}
	id := storeChannelWithHeaders(t, state, "legacy", server.URL, overrides)
	if shown := getUpstreamDetail(t, state, id).ExtraHeaders; shown["Accept-Encoding"] != "br" {
		t.Errorf("detail shows %v, want the stored override", shown)
	}

	path := "/api/admin/upstreams/" + itoa(id)
	response := adminCall(t, http.MethodPost, "/api/admin/upstreams/{id}/models", path+"/models",
		AdminFetchUpstreamModels(state), "")
	if response.Code != http.StatusOK {
		t.Fatalf("listing models returned %d: %s", response.Code, response.Body.String())
	}
	if headers := <-received; headers.Get("accept-encoding") == "br" || headers.Get("x-region") != "eu" {
		t.Errorf("probe sent %v, want the region without the stored encoding", headers)
	}

	fields := fullUpdate("legacy")
	fields["extra_headers"] = overrides
	response = adminCall(t, http.MethodPut, "/api/admin/upstreams/{id}", path,
		AdminUpdateUpstream(state), updateBody(t, fields, ""))
	if response.Code != http.StatusBadRequest {
		t.Errorf("saving the override again returned %d, want 400", response.Code)
	}
}

// 旧规则放进来、现在通不过的头名，转发和探测都拒绝，但表单里要看得见才改得掉。
func TestAStoredInvalidOverrideIsShownButNotProbed(t *testing.T) {
	state := proxyRateLimitState(t)
	id := storeChannelWithHeaders(t, state, "legacy", "http://127.0.0.1:1",
		map[string]string{"X-(Region)": "eu"})

	if shown := getUpstreamDetail(t, state, id).ExtraHeaders; shown["X-(Region)"] != "eu" {
		t.Errorf("detail shows %v, want the stored override", shown)
	}
	response := adminCall(t, http.MethodPost, "/api/admin/upstreams/{id}/models",
		"/api/admin/upstreams/"+itoa(id)+"/models", AdminFetchUpstreamModels(state), "")
	if response.Code != http.StatusBadRequest {
		t.Errorf("probing with an unusable override returned %d, want 400", response.Code)
	}
}

// storeChannelWithHeaders 直接写库，绕过保存时的检查，得到旧版本留下的那种渠道。
func storeChannelWithHeaders(t *testing.T, state *appstate.State, name, baseURL string,
	headers map[string]string) int64 {
	t.Helper()
	input := models.DefaultUpstreamIn()
	input.Name = name
	input.BaseURL = baseURL
	input.ExtraHeaders = headers
	created, err := db.CreateUpstream(context.Background(), state.DB, &input)
	if err != nil {
		t.Fatal(err)
	}
	return created.ID
}

// 覆盖导入时，文档没写分组就保留渠道原有的分组，不能让它只剩默认分组。
func TestAnImportWithoutGroupsKeepsTheChannelsGroups(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()
	vip, err := db.CreateGroup(ctx, state.DB, &models.GroupIn{Name: "vip"})
	if err != nil {
		t.Fatal(err)
	}
	input := models.DefaultUpstreamIn()
	input.Name = "c"
	input.BaseURL = "https://x"
	input.GroupIDs = []int64{vip.ID}
	created, err := db.CreateUpstream(ctx, state.DB, &input)
	if err != nil {
		t.Fatal(err)
	}

	adminCall(t, http.MethodPost, "/import", "/import", AdminImportUpstreams(state),
		`{"mode":"overwrite","channels":[{"name":"c","base_url":"https://y"}]}`)
	ids, err := db.ListUpstreamGroupIDs(ctx, state.DB, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != vip.ID {
		t.Errorf("groups = %v, want [%d] kept", ids, vip.ID)
	}
}

// 归档的渠道经过导出再导入，取消归档时要恢复的状态不能丢：归档期间 enabled 总是
// false，原先没带这个状态，渠道取消归档后就成了停用。
func TestAnArchivedChannelComesBackAsItWasBeforeTheArchive(t *testing.T) {
	source := upstreamTestState(t)
	ctx := context.Background()
	input := models.DefaultUpstreamIn()
	input.Name = "parked"
	input.BaseURL = "https://x"
	created, err := db.CreateUpstream(ctx, source.DB, &input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetUpstreamArchived(ctx, source.DB, created.ID, true); err != nil {
		t.Fatal(err)
	}
	exported := adminCall(t, http.MethodPost, "/export", "/export", AdminExportUpstreams(source), `{}`)
	if !strings.Contains(exported.Body.String(), `"enabled_before_archive":true`) {
		t.Fatalf("export lacks the state before the archive: %s", exported.Body.String())
	}

	var document struct {
		Channels json.RawMessage `json:"channels"`
	}
	json.Unmarshal(exported.Body.Bytes(), &document)
	if _, err := source.DB.Exec(`DELETE FROM upstreams`); err != nil {
		t.Fatal(err)
	}
	adminCall(t, http.MethodPost, "/import", "/import", AdminImportUpstreams(source),
		`{"mode":"skip","channels":`+string(document.Channels)+`}`)

	row, _, err := db.GetUpstreamByName(ctx, source.DB, "parked")
	if err != nil || row.Archived != 1 || row.Enabled != 0 {
		t.Fatalf("imported archived=%d enabled=%d err=%v, want archived and off", row.Archived, row.Enabled, err)
	}
	restored, err := db.SetUpstreamArchived(ctx, source.DB, row.ID, false)
	if err != nil || !restored.Enabled {
		t.Errorf("unarchived enabled=%v err=%v, want it back on", restored.Enabled, err)
	}
}

// 归档的渠道不能拨启用开关。原先照写不误，渠道就同时处于归档和启用。
func TestAnArchivedChannelCannotBeSwitched(t *testing.T) {
	state := upstreamTestState(t)
	ctx := context.Background()
	input := models.DefaultUpstreamIn()
	input.Name = "parked"
	input.BaseURL = "https://x"
	created, err := db.CreateUpstream(ctx, state.DB, &input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetUpstreamArchived(ctx, state.DB, created.ID, true); err != nil {
		t.Fatal(err)
	}

	path := "/api/admin/upstreams/" + strconv.FormatInt(created.ID, 10) + "/enabled"
	response := adminCall(t, http.MethodPatch, "/api/admin/upstreams/{id}/enabled", path,
		AdminSetUpstreamEnabled(state), `{"enabled":true}`)
	if response.Code != http.StatusBadRequest {
		t.Errorf("returned %d, want 400", response.Code)
	}
}
