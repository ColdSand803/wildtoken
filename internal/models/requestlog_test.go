package models

import (
	"encoding/json"
	"testing"
)

// 详情的 JSON 把日志字段、各次尝试和载荷放在同一层。没存过的载荷是 null，只尝试过
// 一次的请求没有 attempts。
func TestLogDetailSerializesOnOneLevel(t *testing.T) {
	encode := func(detail RequestLogDetailOut) map[string]json.RawMessage {
		t.Helper()
		body, err := json.Marshal(detail)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}

	fields := encode(RequestLogDetailOut{
		RequestLogOut:     RequestLogOut{ID: 2, Path: "chat/completions"},
		Attempts:          []RequestLogOut{{ID: 1, Retried: true}, {ID: 2}},
		DownstreamRequest: json.RawMessage(`{"method":"POST"}`),
	})
	for name, want := range map[string]string{
		"id":                  `2`,
		"path":                `"chat/completions"`,
		"downstream_request":  `{"method":"POST"}`,
		"upstream_request":    `null`,
		"upstream_response":   `null`,
		"downstream_response": `null`,
	} {
		if got := string(fields[name]); got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
	var attempts []RequestLogOut
	if err := json.Unmarshal(fields["attempts"], &attempts); err != nil || len(attempts) != 2 {
		t.Errorf("attempts = %s, want both rows", fields["attempts"])
	}

	if _, present := encode(RequestLogDetailOut{})["attempts"]; present {
		t.Error("a request tried once carries an attempts key")
	}
}
