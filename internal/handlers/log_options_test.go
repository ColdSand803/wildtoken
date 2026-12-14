package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
)

func TestLogOptionNamesAndFilteredPagination(t *testing.T) {
	state := activeLogTestState(t)
	_, err := state.DB.Exec(`INSERT INTO request_logs
        (id, method, path, upstream_name, downstream_token_name, request_model, upstream_model, client_ip, status_code)
        VALUES
        (1, 'POST', '/v1', 'east', 'test+a', 'alias', 'gpt-x', '192.0.2.1', 503),
        (2, 'POST', '/v1', 'west', 'test+a', 'alias', 'gpt-x', '192.0.2.1', 503),
        (3, 'POST', '/v1', 'east', 'test+b', 'alias', 'gpt-x', '192.0.2.1', 503),
        (4, 'POST', '/v1', 'east', 'test+a', 'alias', 'other', '192.0.2.1', 503),
        (5, 'POST', '/v1', 'east', 'test+a', 'alias', 'gpt-x', '192.0.2.2', 503),
        (6, 'POST', '/v1', 'east', 'test+a', 'gpt-x', NULL, '192.0.2.1', 503)`)
	if err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	AdminLogOptions(state).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/admin/logs/options", nil))
	var options map[string][]string
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &options) != nil {
		t.Fatalf("status %d, body %s", recorder.Code, recorder.Body.String())
	}
	for key, want := range map[string][]string{
		"upstream_names": {"east", "west"},
		"token_names":    {"test+a", "test+b"},
		"models":         {"gpt-x", "alias", "other"},
		"client_ips":     {"192.0.2.1", "192.0.2.2"},
	} {
		if !slices.Equal(options[key], want) {
			t.Errorf("%s = %v, want %v", key, options[key], want)
		}
	}

	query := "limit=1&search=503&token_name=+test%2Ba+&model=GPT&upstream_name=east&client_ip=192.0.2.1"
	page := listLogsPage(t, state, query)
	if !page.HasMore || page.NextCursor == nil || len(page.Items) != 1 || page.Items[0].ID != 6 {
		t.Fatalf("first page: %+v", page)
	}
	page = listLogsPage(t, state, query+"&before_id=6&before_created_at="+url.QueryEscape(page.NextCursor.CreatedAt))
	if page.HasMore || len(page.Items) != 1 || page.Items[0].ID != 1 {
		t.Fatalf("next page: %+v", page)
	}
}
