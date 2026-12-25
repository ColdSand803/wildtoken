package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// Bearer 请求的预检会列出 Authorization，单独一个 "*" 并不包括它：以前浏览器会
// 拒绝网页客户端的所有这类调用。
func TestAPreflightIsAnsweredWithTheHeadersItAskedFor(t *testing.T) {
	handler := allowAnyOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a preflight reached the handler")
	}))
	request := httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
	request.Header.Set("access-control-request-headers", "authorization, content-type")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", recorder.Code)
	}
	if got := recorder.Header().Get("access-control-allow-headers"); got != "authorization, content-type" {
		t.Errorf("allow-headers = %q, want the requested headers", got)
	}
}

// 访问挂载点时，去掉前缀后路径为空，以前 FileServer 会把它变成 "/" 并列出目录。
func TestTheStaticMountPointIsNotListed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	handler := http.StripPrefix("/static", noDirectoryListing(http.FileServer(http.Dir(dir))))

	for path, want := range map[string]int{
		"/static":         http.StatusNotFound,
		"/static/":        http.StatusNotFound,
		"/static/app.css": http.StatusOK,
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != want {
			t.Errorf("%s: status %d, want %d", path, recorder.Code, want)
		}
	}
}

// IPv6 主机要加方括号；"http://::1:3100" 这种地址浏览器打不开。
func TestTheAdminURLBracketsAnIPv6Host(t *testing.T) {
	if got := AdminURLFromSettings("::1", 3100); got != "http://[::1]:3100/console" {
		t.Errorf("url = %q", got)
	}
	if got := AdminURLFromSettings("0.0.0.0", 3100); got != "http://127.0.0.1:3100/console" {
		t.Errorf("url = %q", got)
	}
}
