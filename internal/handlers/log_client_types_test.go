package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 日志页的客户端筛选读这个列表，所以在这里把它的结构固定下来。
func TestLogClientTypesListsTheClientsInTheLogs(t *testing.T) {
	state := upstreamTestState(t)
	for _, clientType := range []string{"pi", "axonhub", "pi"} {
		if _, err := state.DB.Exec(
			"INSERT INTO request_logs (method, path, client_type) VALUES ('POST', 'chat/completions', ?)",
			clientType); err != nil {
			t.Fatal(err)
		}
	}

	recorder := httptest.NewRecorder()
	AdminListLogClientTypes(state).ServeHTTP(recorder,
		httptest.NewRequest(http.MethodGet, "/api/admin/logs/clients", nil))
	body := strings.TrimSpace(recorder.Body.String())
	if recorder.Code != http.StatusOK || body != `{"client_types":["axonhub","pi"]}` {
		t.Errorf("status %d, body %s", recorder.Code, body)
	}
}
