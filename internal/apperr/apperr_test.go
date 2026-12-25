package apperr

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAWrappedAppErrorKeepsItsOwnStatus(t *testing.T) {
	// 以前直接做类型断言，认不出用 %w 包装过的错误，「未找到」经过这样一层就
	// 变成 500。
	wrapped := fmt.Errorf("loading the channel: %w", NotFound("upstream not found"))

	recorder := httptest.NewRecorder()
	WriteError(recorder, wrapped)

	if recorder.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 for a wrapped not-found", recorder.Code)
	}

	var appErr *AppError
	if !errors.As(wrapped, &appErr) {
		t.Fatal("errors.As did not find the wrapped AppError")
	}
	if appErr.Kind != KindNotFound {
		t.Errorf("kind = %v, want KindNotFound", appErr.Kind)
	}
}

func TestErrorKindsMapOntoTheirStatuses(t *testing.T) {
	for _, testCase := range []struct {
		err        *AppError
		wantStatus int
	}{
		{NotFound("gone"), http.StatusNotFound},
		{BadRequest("bad"), http.StatusBadRequest},
		{Conflict("taken"), http.StatusConflict},
		{Upstream("upstream said no"), http.StatusBadGateway},
		{Internal("the detail that used to vanish"), http.StatusInternalServerError},
	} {
		status, message := testCase.err.StatusAndMessage()
		if status != testCase.wantStatus {
			t.Errorf("%v status = %d, want %d", testCase.err.Kind, status, testCase.wantStatus)
		}
		if message == "" {
			t.Errorf("%v produced an empty message", testCase.err.Kind)
		}
	}
}
