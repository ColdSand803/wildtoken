// Package apperr 把业务错误映射成 HTTP 响应。
package apperr

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
)

// Kind 是 AppError 的分类，处理函数据此对应到状态码。
type Kind int

const (
	KindNotFound Kind = iota
	KindBadRequest
	KindConflict
	KindUpstream
	KindInternal
	KindDatabase
	KindJSON
	KindGatewayTimeout
)

// AppError 是所有处理函数返回的错误类型。
type AppError struct {
	Kind Kind
	Msg  string
	Err  error
}

func (e *AppError) Error() string {
	prefix := map[Kind]string{
		KindNotFound:   "not found",
		KindBadRequest: "bad request",
		KindConflict:   "conflict",
		KindUpstream:   "upstream error",
		KindInternal:   "internal error",
		KindDatabase:   "database error",
		KindJSON:       "JSON error",

		KindGatewayTimeout: "gateway timeout",
	}[e.Kind]
	if e.Err != nil && e.Msg == "" {
		return fmt.Sprintf("%s: %v", prefix, e.Err)
	}
	return fmt.Sprintf("%s: %s", prefix, e.Msg)
}

func (e *AppError) Unwrap() error { return e.Err }

func NotFound(msg string) *AppError   { return &AppError{Kind: KindNotFound, Msg: msg} }
func BadRequest(msg string) *AppError { return &AppError{Kind: KindBadRequest, Msg: msg} }
func Conflict(msg string) *AppError   { return &AppError{Kind: KindConflict, Msg: msg} }
func Upstream(msg string) *AppError   { return &AppError{Kind: KindUpstream, Msg: msg} }
func Internal(msg string) *AppError   { return &AppError{Kind: KindInternal, Msg: msg} }

// GatewayTimeout 表示上游没有及时应答。
func GatewayTimeout(msg string) *AppError { return &AppError{Kind: KindGatewayTimeout, Msg: msg} }

// Database 包装数据库驱动的错误；细节只进日志，不进响应。
func Database(err error) *AppError { return &AppError{Kind: KindDatabase, Err: err} }

// JSON 包装序列化错误。
func JSON(err error) *AppError { return &AppError{Kind: KindJSON, Err: err} }

// StatusAndMessage 返回客户端能看到的状态码和消息；不能透露给调用方的错误细节记
// 入日志。
func (e *AppError) StatusAndMessage() (int, string) {
	switch e.Kind {
	case KindNotFound:
		return http.StatusNotFound, e.Msg
	case KindBadRequest:
		return http.StatusBadRequest, e.Msg
	case KindConflict:
		return http.StatusConflict, e.Msg
	case KindUpstream:
		return http.StatusBadGateway, e.Msg
	case KindGatewayTimeout:
		return http.StatusGatewayTimeout, e.Msg
	case KindDatabase:
		slog.Error("database error", "error", e.Err)
		return http.StatusInternalServerError, "internal database error"
	case KindJSON:
		slog.Error("JSON error", "error", e.Err)
		return http.StatusInternalServerError, "internal JSON error"
	default:
		// 以前 KindInternal 走到这里不记日志，Internal() 带的诊断信息全部丢掉：
		// 管理员只看到一个 500，原因无处可查。
		slog.Error("internal error", "detail", e.Msg, "error", e.Err)
		return http.StatusInternalServerError, "internal server error"
	}
}

// Write 把错误写成响应体 `{"error": ...}`，所有客户端都按这个格式读取。
func (e *AppError) Write(w http.ResponseWriter) {
	status, message := e.StatusAndMessage()
	WriteJSON(w, status, map[string]string{"error": message})
}

// WriteJSON 把 value 序列化为 JSON 响应体。
func WriteJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		slog.Error("could not serialize response", "error", err)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"internal JSON error"}`))
		return
	}
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// WriteError 输出任意错误，不是 AppError 的按内部错误处理。
//
// 这里用 errors.As 匹配，不用类型断言，所以 AppError 在某一层用 %w 包装后，仍按
// 自己的状态码响应。以前直接断言，包装过的「未找到」全变成 500。
func WriteError(w http.ResponseWriter, err error) {
	var appErr *AppError
	if !errors.As(err, &appErr) {
		appErr = Internal(err.Error())
	}
	appErr.Write(w)
}
