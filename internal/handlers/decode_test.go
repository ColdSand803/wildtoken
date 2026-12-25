package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/liguangsheng/wildtoken/internal/models"
)

func postJSON(body string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	request.Header.Set("content-type", "application/json")
	return request
}

// TestChannelPayloadsTolerateTheSharedConsoleForm 防止渠道创建再次失败：旧版
// 控制台的新建和更新共用一张表单，总会带上 clear_api_key，而只有更新的载荷
// 声明了这个字段；照着它写的脚本现在还会这样提交。
func TestChannelPayloadsTolerateTheSharedConsoleForm(t *testing.T) {
	body := `{"name":"ch","base_url":"https://example.test","api_key":"sk-x",
        "model_names":["m"],"model_prefixes":[],"model_mappings":{},
        "priority":100,"weight":100,"auto_weight_enabled":true,"enabled":true,
        "extra_headers":{},"timeout_seconds":300,"clear_api_key":false}`

	// 创建时解码到 UpstreamIn，它没有 clear_api_key 字段。
	create := models.DefaultUpstreamIn()
	if err := decodeJSON(httptest.NewRecorder(), postJSON(body), &create); err != nil {
		t.Fatalf("creation rejected the shared form: %v", err)
	}
	if create.Name != "ch" || len(create.ModelNames) != 1 {
		t.Errorf("creation decoded incorrectly: %+v", create)
	}

	// 更新的载荷声明了它，必须按提交的值生效。
	update := models.UpstreamUpdate{UpstreamIn: models.DefaultUpstreamIn()}
	if err := decodeJSON(httptest.NewRecorder(), postJSON(strings.Replace(body,
		`"clear_api_key":false`, `"clear_api_key":true`, 1)), &update); err != nil {
		t.Fatalf("update rejected the shared form: %v", err)
	}
	if !update.ClearAPIKey {
		t.Error("clear_api_key was not decoded by the update payload")
	}
}

// TestStrictPayloadsStillRejectUnknownFields 防止 Rust 原版标了
// deny_unknown_fields 的那些接口悄悄接受拼错的字段。
func TestStrictPayloadsStillRejectUnknownFields(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		body   string
		target func() any
	}{
		{"APITokenIn", `{"name":"t","typo_field":1}`,
			func() any { return &models.APITokenIn{} }},
		{"APITokenUpdateIn", `{"name":"t","typo_field":1}`,
			func() any { return &models.APITokenUpdateIn{} }},
		{"RuntimeSettingsIn", `{"revision":1,"typo_field":1}`,
			func() any { return &models.RuntimeSettingsIn{} }},
		{"AdminTokenRotateIn", `{"token":"x","typo_field":1}`,
			func() any { return &models.AdminTokenRotateIn{} }},
		{"ModelTestPromptTemplateIn", `{"name":"n","typo_field":1}`,
			func() any { return &models.ModelTestPromptTemplateIn{} }},
		{"ModelTestRequest", `{"model":"m","typo_field":1}`,
			func() any { return &models.ModelTestRequest{} }},
		{"UpstreamEnabledIn", `{"enabled":true,"typo_field":1}`,
			func() any { return &models.UpstreamEnabledIn{} }},
		{"UpstreamPriorityIn", `{"priority":10,"typo_field":1}`,
			func() any { return &models.UpstreamPriorityIn{} }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if err := decodeStrictJSON(httptest.NewRecorder(), postJSON(testCase.body), testCase.target()); err == nil {
				t.Error("an unknown field was accepted")
			}
			// 同一份正文去掉拼错的字段后，仍要能解码。
			clean := strings.Replace(testCase.body, `,"typo_field":1`, "", 1)
			if err := decodeStrictJSON(httptest.NewRecorder(), postJSON(clean), testCase.target()); err != nil {
				t.Errorf("a well-formed body was rejected: %v", err)
			}
		})
	}
}

// TestLenientPayloadsIgnoreExtraFields 说明用 decodeJSON 的接口允许带多余字段，
// 与 Rust 里有意不加 deny_unknown_fields 的结构体一致。
func TestLenientPayloadsIgnoreExtraFields(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		body   string
		target func() any
	}{
		{"ModelFetchIn", `{"base_url":"https://example.test","extra":1}`,
			func() any { return &models.ModelFetchIn{} }},
		{"TestRequest", `{"path":"/v1/models","extra":1}`,
			func() any { return &models.TestRequest{} }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if err := decodeJSON(httptest.NewRecorder(), postJSON(testCase.body), testCase.target()); err != nil {
				t.Errorf("an extra field was rejected: %v", err)
			}
		})
	}
}

// TestDecodedChannelSurvivesARoundTrip 检查控制台读出渠道后再提交回来的载荷仍能
// 解码，编辑对话框就是这么做的。
func TestDecodedChannelSurvivesARoundTrip(t *testing.T) {
	detail := models.UpstreamDetailOut{
		ID: 1, Name: "ch", BaseURL: "https://example.test",
		ModelNames: []string{"m"}, ModelPrefixes: []string{},
		ModelMappings: map[string]string{}, ExtraHeaders: map[string]string{},
		Priority: 100, Weight: 100, AutoWeightEnabled: true, Enabled: true,
		TimeoutSeconds: 300,
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	update := models.UpstreamUpdate{UpstreamIn: models.DefaultUpstreamIn()}
	if err := decodeJSON(httptest.NewRecorder(), postJSON(string(encoded)), &update); err != nil {
		t.Fatalf("a channel read back from the API did not decode: %v", err)
	}
	if update.Name != "ch" || update.Priority != 100 {
		t.Errorf("round trip lost data: %+v", update)
	}
}
