// Package handlers 实现 WildToken 提供的 HTTP 接口。
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/middleware"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/proxy"
)

// maxDownstreamBodyBytes 限制下游请求体的大小，免得一个调用方用不限大小的上传
// 耗尽内存。
const maxDownstreamBodyBytes = 50 * 1024 * 1024

// hopByHopResponseHeaders 是不能回传给下游客户端的响应头。
var hopByHopResponseHeaders = []string{
	"connection",
	"keep-alive",
	"transfer-encoding",
	"te",
	"trailer",
	"upgrade",
	"proxy-authenticate",
	"proxy-authorization",
	"content-encoding",
	"content-length",
}

// readDownstreamBody 按声明的长度一次分配好内存，再读入请求体。io.ReadAll 每次
// 只扩四分之一，22 MiB 的上传读进来要分配 120 MiB。声明的长度超过上限时，一个
// 字节都不读就拒绝。
func readDownstreamBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.ContentLength > maxDownstreamBodyBytes {
		return nil, &http.MaxBytesError{Limit: maxDownstreamBodyBytes}
	}
	reader := http.MaxBytesReader(w, r.Body, maxDownstreamBodyBytes)
	if r.ContentLength <= 0 {
		// 分块传输：读完才知道长度。
		return io.ReadAll(reader)
	}
	body := make([]byte, r.ContentLength)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	return body, nil
}

// upstreamSelector 从请求头或查询参数读取显式指定的渠道。
func upstreamSelector(r *http.Request) *string {
	if value := strings.TrimSpace(r.Header.Get("x-wildtoken-upstream")); value != "" {
		return &value
	}
	if value := r.URL.Query().Get("upstream"); value != "" {
		return &value
	}
	return nil
}

// writeProtocolError 按调用方协议要求的格式返回错误。
func writeProtocolError(w http.ResponseWriter, status int, path, message, errorType string) {
	if models.IsAnthropicMessages(models.ProxyPath(path)) {
		apperr.WriteJSON(w, status, map[string]any{
			"type":  "error",
			"error": map[string]string{"type": errorType, "message": message},
		})
		return
	}
	apperr.WriteJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errorType,
			"code":    nil,
		},
	})
}

// writeProxyError 按调用方的协议答复转发失败的请求，和这条路径上的其他拒绝一致。
// 以前只返回 {"error": "..."}，Anthropic SDK 完全读不出这个错误。
func writeProxyError(w http.ResponseWriter, path string, err error) {
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) {
		appErr = apperr.Internal(err.Error())
	}
	status, message := appErr.StatusAndMessage()
	writeProtocolError(w, status, path, message, "api_error")
}

// UpstreamRateLimitedCode 在拒绝响应的顶层标明「所有可路由的渠道都已达到限速」，和
// 中间件拒绝 API Key 时的做法一致：两家厂商的错误格式都不认的调用方，可以按它判断。
const UpstreamRateLimitedCode = "UPSTREAM_RATE_LIMITED"

// UpstreamRateLimitedMessage 是随 code 一起返回、给管理员看的概述。
const UpstreamRateLimitedMessage = "渠道请求频率超限"

// writeUpstreamRateLimitRejection 用来答复这种情况：路由找到了候选渠道，但它们
// 当前全部达到限速。
//
// 限速窗口滑过去，拒绝自然解除，所以两家厂商的格式都用各自的限速错误，SDK 的
// 重试逻辑认的就是它。响应体里把拒绝写了两遍，原因和令牌侧的拒绝相同：厂商的
// SDK 只看 `error` 里面，针对本网关编写的调用方读顶层的 code。
func writeUpstreamRateLimitRejection(w http.ResponseWriter, path string) {
	detail := "所有可路由渠道均已达到限速，请稍后重试"
	body := map[string]any{
		"code":    UpstreamRateLimitedCode,
		"message": UpstreamRateLimitedMessage,
	}
	if models.IsAnthropicMessages(models.ProxyPath(path)) {
		body["type"] = "error"
		body["error"] = map[string]string{"type": "rate_limit_error", "message": detail}
	} else {
		body["error"] = map[string]string{
			"message": detail,
			"type":    "rate_limit_exceeded",
			"code":    "rate_limit_exceeded",
		}
	}
	apperr.WriteJSON(w, http.StatusTooManyRequests, body)
}

// modelNotAllowedMessage 说明令牌的模型白名单为什么拒绝了请求。
func modelNotAllowedMessage(model *string) string {
	if model == nil {
		return "this API key is restricted to specific models; the request names none"
	}
	return "this API key is not allowed to use model " + strconv.Quote(*model)
}

// filterAllowedModelIDs 只保留令牌白名单放行的 id。
func filterAllowedModelIDs(ids, allowed []string) []string {
	if len(allowed) == 0 {
		return ids
	}
	kept := []string{}
	for _, id := range ids {
		if models.ModelAllowed(allowed, id) {
			kept = append(kept, id)
		}
	}
	return kept
}

// noRouteReason 说明路由为什么没有找到渠道。
//
// 这段文字既写进给下游的错误正文，也写进请求日志，看到 503 时不用重现请求，就能
// 查到当时请求的模型和指定的渠道。分组名也写在里面：分组互相隔离，同一个模型对
// 这个令牌可路由，对另一个可能就不行；不写分组，就分不清这个 503 是分组的缘故，
// 还是渠道配错了。
func noRouteReason(selector, model *string, groupName string) string {
	target := "a request without a model"
	if model != nil {
		target = "model " + strconv.Quote(*model)
	}
	scope := " in group " + strconv.Quote(groupName)
	if selector != nil {
		return "no enabled upstream matches " + target + scope +
			" on the requested channel " + strconv.Quote(*selector)
	}
	return "no enabled upstream matches " + target + scope
}

// abortLogGuard 给转发层来不及记日志就结束的请求补上日志。
//
// Rust 版靠 Drop 触发它。Go 没有析构函数，所以每条退出路径都要调用 disarm 或某
// 个写日志的方法；处理函数还用 defer 调用 finish 兜底，防备 panic 和忘了调用就
// 提前返回的路径。
//
// 请求的在途登记条目也由它持有。两者在同样的调用点记录同样的事实，放在一起，
// 控制台的实时视图才不会和它最终变成的日志对不上。
type abortLogGuard struct {
	logWriter *proxy.LogWriter
	startedAt time.Time
	entry     *proxy.LogEntry
	active    *proxy.ActiveRequest
	// requestID 写在这个请求产生的每一行日志上，包括各次尝试的行。
	requestID int64
}

func newAbortLogGuard(logWriter *proxy.LogWriter, active *proxy.ActiveRequest,
	method, path string) *abortLogGuard {
	status := int32(499)
	message := "client disconnected before proxy completed"
	// 用随机数而不用计数，重启之后 id 也不会重复。只求唯一：就算碰上 2^63 分
	// 之一的重复，后果也只是两份尝试列表并在一起。
	requestID := rand.Int64N(1<<63-1) + 1
	return &abortLogGuard{
		logWriter: logWriter,
		active:    active,
		startedAt: time.Now(),
		requestID: requestID,
		entry: &proxy.LogEntry{
			Method:     method,
			Path:       path,
			StatusCode: &status,
			Error:      &message,
			RequestID:  requestID,
		},
	}
}

func (g *abortLogGuard) setModel(model *string) {
	g.active.SetModel(model)
	if g.entry == nil {
		return
	}
	g.entry.Model = model
	g.entry.RequestModel = model
}

func (g *abortLogGuard) setDownstreamToken(tokenID int64, tokenName string) {
	if tokenID <= 0 {
		return
	}
	g.active.SetDownstreamToken(tokenID, tokenName)
	if g.entry == nil {
		return
	}
	g.entry.DownstreamTokenID = &tokenID
	g.entry.DownstreamTokenName = &tokenName
}

// clientIP 得出调用方的地址，供日志行使用。
//
// 服务部署在反向代理后面，套接字的对端是代理，调用方的地址在转发头里。
// X-Forwarded-For 是一个列表，每经过一跳就在右边追加一项，所以最初的客户端在最左边。
//
// 只读第一项，并限制长度：即使在代理后面，攻击者也能影响这个头，不限长度的话，
// 再长的值也会原样写进每一行日志。
func clientIP(r *http.Request) string {
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		first, _, _ := strings.Cut(forwarded, ",")
		if address := strings.TrimSpace(first); address != "" {
			return boundedClientIP(address)
		}
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		return boundedClientIP(real)
	}
	// RemoteAddr 带端口。端口标识的是连接而不是调用方，同一个客户端每次请求
	// 都不一样。
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return boundedClientIP(host)
	}
	return boundedClientIP(r.RemoteAddr)
}

// maxClientIPChars 限制取自请求头的地址长度。带 zone 的 IPv6 约 45 个字符，这个
// 上限留有余量，又不会让日志行带上任意内容。
const maxClientIPChars = 64

func boundedClientIP(address string) string {
	if len(address) > maxClientIPChars {
		return address[:maxClientIPChars]
	}
	return address
}

func (g *abortLogGuard) setClientIP(address string) {
	if address == "" {
		return
	}
	// 在途行也显示这一列，所以两边都写。
	g.active.SetClientIP(address)
	if g.entry == nil {
		return
	}
	g.entry.ClientIP = &address
}

func (g *abortLogGuard) setClientType(clientType string) {
	g.active.SetClientType(clientType)
	if g.entry == nil {
		return
	}
	g.entry.ClientType = &clientType
}

func (g *abortLogGuard) setDeclaredClient(name string) {
	if name == "" {
		return
	}
	g.active.SetDeclaredClient(name)
	if g.entry == nil {
		return
	}
	g.entry.DeclaredClient = &name
}

// setKey 记下这次尝试用的 Key；渠道没有 Key 时是零值。
func (g *abortLogGuard) setKey(key models.UpstreamKey) {
	g.active.SetKey(key.ID, key.Name)
	if g.entry == nil {
		return
	}
	g.entry.UpstreamKeyID = key.ID
	g.entry.UpstreamKeyName = key.Name
}

func (g *abortLogGuard) setUpstream(upstreamID int64, upstreamName string, forwardModel *string) {
	g.active.SetUpstream(upstreamID, upstreamName, forwardModel)
	if g.entry == nil {
		return
	}
	g.entry.UpstreamID = &upstreamID
	g.entry.UpstreamName = &upstreamName
	g.entry.UpstreamModel = forwardModel
	if forwardModel != nil {
		g.entry.Model = forwardModel
	}
}

// setPreparedRequest 记下这次准备好的尝试的全部已知信息：快照给中断日志用，
// 思考强度同时给中断日志和控制台的在途视图用。
//
// 思考强度以前在这里丢掉了。ProxyRequest 会在自己写的日志里填上它，只有这个守卫
// 写的行没有，也就是客户端断开，或者渠道的请求头构建不出来的时候；而翻看这类
// 请求，想知道的恰恰就是当时的思考强度。
func (g *abortLogGuard) setPreparedRequest(prepared *proxy.PreparedRequest) {
	g.active.SetReasoningEffort(prepared.ReasoningEffort, prepared.UpstreamReasoningEffort)
	if g.entry == nil {
		return
	}
	g.entry.DownstreamRequest = prepared.DownstreamSnapshot
	g.entry.UpstreamRequest = prepared.UpstreamSnapshot
	g.entry.ReasoningEffort = prepared.ReasoningEffort
	g.entry.UpstreamReasoningEffort = prepared.UpstreamReasoningEffort
}

// disarm 放弃对日志的所有权，因为转发层已经写了一条。
func (g *abortLogGuard) disarm() { g.entry = nil }

// logAttempt 把一次失败的尝试单独记成一行，守卫仍然生效：请求会转去别的渠道，由
// 那边记录最终结果。这一行标为已重试，因为后面总有一行会记下结局。
func (g *abortLogGuard) logAttempt(upstream *models.UpstreamRow, key models.UpstreamKey,
	statusCode int32, message string) {
	if g.entry == nil {
		return
	}
	entry := *g.entry
	entry.Retried = true
	upstreamID, upstreamName := upstream.ID, upstream.Name
	entry.UpstreamID = &upstreamID
	entry.UpstreamName = &upstreamName
	entry.UpstreamKeyID, entry.UpstreamKeyName = key.ID, key.Name
	entry.StatusCode = &statusCode
	entry.Error = &message
	entry.DurationMs = g.elapsed()
	g.logWriter.Schedule(entry)
}

// logAndDisarm 记录具体的失败，代替默认的中断。
func (g *abortLogGuard) logAndDisarm(statusCode int32, message string) {
	entry := g.entry
	g.entry = nil
	if entry == nil {
		return
	}
	entry.StatusCode = &statusCode
	entry.Error = &message
	entry.DurationMs = g.elapsed()
	g.logWriter.Schedule(*entry)
}

// finish 释放在途条目；没有别的路径认领日志时，写下默认的中断日志。
//
// 释放放在这里而不放在 disarm 里，是因为处理函数用 defer 调用 finish，而在把
// 答复流式发给下游之前就先 disarm 了：finish 运行之前，流式响应都还在途。
func (g *abortLogGuard) finish() {
	g.active.Release()

	entry := g.entry
	g.entry = nil
	if entry == nil {
		return
	}
	entry.DurationMs = g.elapsed()
	g.logWriter.Schedule(*entry)
}

func (g *abortLogGuard) elapsed() *int32 {
	measured := int32(time.Since(g.startedAt).Milliseconds())
	return &measured
}

// ProxyHandler 把 /v1 下的推理请求转发给上游提供商，OpenAI 和 Anthropic 两种
// 协议都接受。
func ProxyHandler(state *appstate.State) http.HandlerFunc {
	return proxyHandler(state, nil)
}

// admin 只由已鉴权的调试入口提供，不接受请求头或请求体中的身份。
func proxyHandler(state *appstate.State, admin *middleware.DownstreamAuth) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, ok := middleware.DownstreamAuthFrom(r.Context())
		if admin != nil {
			auth, ok = *admin, true
		}
		if !ok {
			writeProtocolError(w, http.StatusUnauthorized, r.URL.Path,
				"Incorrect API key provided", "invalid_api_key")
			return
		}

		// /v1/ 之后的路径，例如 "chat/completions"。
		path := models.ProxyPath(r.URL.Path)

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r = r.WithContext(ctx)
		cancelRequest := func() {
			cancel()
			if r.Body != nil {
				_ = r.Body.Close()
			}
		}
		active := state.ActiveRequests.BeginCancelable(r.Method, path, cancelRequest)
		guard := newAbortLogGuard(state.LogWriter, active, r.Method, path)
		defer guard.finish()
		guard.setDownstreamToken(auth.TokenID, auth.TokenName)
		guard.setClientType(auth.ClientType)
		guard.setDeclaredClient(auth.DeclaredClient)
		guard.setClientIP(clientIP(r))

		if !models.ProxyEndpointAllowed(r.Method, path) {
			guard.logAndDisarm(http.StatusNotFound, "endpoint is not relayed")
			writeProtocolError(w, http.StatusNotFound, r.URL.Path,
				"this endpoint is not available through the gateway", "not_found_error")
			return
		}

		body, err := readDownstreamBody(w, r)
		if err != nil {
			// 请求体超过上限是调用方的错；其他情况都说明调用方在上传途中断开了。
			var maxBytesError *http.MaxBytesError
			if errors.As(err, &maxBytesError) {
				guard.logAndDisarm(http.StatusRequestEntityTooLarge,
					"failed to read downstream request body: "+err.Error())
				writeProtocolError(w, http.StatusRequestEntityTooLarge, r.URL.Path,
					"request body exceeds 50 MiB", "request_too_large")
				return
			}
			guard.logAndDisarm(499,
				"client disconnected while reading downstream request body: "+err.Error())
			apperr.BadRequest("failed to read body: " + err.Error()).Write(w)
			return
		}

		parsedBody, err := proxy.ParseRequestBody(r.Header, body)
		if err != nil {
			guard.logAndDisarm(http.StatusBadRequest, err.Error())
			writeProtocolError(w, http.StatusBadRequest, path, err.Error(), "invalid_request_error")
			return
		}
		model := parsedBody.Model()
		route, err := loadResponseRoute(r, state, auth.TokenID, path, parsedBody)
		if err != nil {
			status := int32(http.StatusInternalServerError)
			var appErr *apperr.AppError
			if errors.As(err, &appErr) {
				code, _ := appErr.StatusAndMessage()
				status = int32(code)
			}
			guard.logAndDisarm(status, err.Error())
			writeProxyError(w, path, err)
			return
		}
		if route != nil && model == nil && route.RequestModel != "" {
			model = &route.RequestModel
		}
		guard.setModel(model)

		// 在路由之前检查，不放行的模型到不了任何渠道。受限的令牌必须指明模型，
		// 否则无从检查。
		if len(auth.AllowedModels) > 0 &&
			(model == nil || !models.ModelAllowed(auth.AllowedModels, *model)) {
			message := modelNotAllowedMessage(model)
			guard.logAndDisarm(http.StatusForbidden, message)
			writeProtocolError(w, http.StatusForbidden, r.URL.Path, message, "permission_error")
			return
		}

		if route != nil && len(auth.AllowedModels) > 0 &&
			!models.ModelAllowed(auth.AllowedModels, route.RequestModel) {
			message := modelNotAllowedMessage(&route.RequestModel)
			guard.logAndDisarm(http.StatusForbidden, message)
			writeProtocolError(w, http.StatusForbidden, path, message, "permission_error")
			return
		}

		selector := upstreamSelector(r)

		runtimeSettings := state.Runtime.Get()
		policy := proxy.NewAutoWeightPolicy(&runtimeSettings)

		// 直接指定的渠道只解析一次，重试循环复用这个结果：再选一遍，选中的也
		// 只会是同一个渠道。
		var directSelection *proxy.Selection
		if selector != nil {
			directSelection, err = proxy.SelectUpstream(r.Context(), state.DB, state.Routing,
				state.AutoWeight, policy, selector, model, auth.GroupID, nil)
			if err != nil {
				guard.logAndDisarm(500, "upstream selection failed: "+err.Error())
				writeProxyError(w, r.URL.Path, err)
				return
			}
		}

		if route != nil {
			selector, err = responseRouteSelector(route, directSelection, selector)
			if err != nil {
				guard.logAndDisarm(http.StatusNotFound, err.Error())
				writeProxyError(w, path, err)
				return
			}
			directSelection, err = proxy.SelectUpstream(r.Context(), state.DB, state.Routing,
				state.AutoWeight, policy, selector, model, auth.GroupID, nil)
			if err != nil || directSelection == nil || directSelection.Upstream.ID != route.UpstreamID {
				if err == nil {
					err = apperr.NotFound("response channel is no longer available")
				}
				guard.logAndDisarm(http.StatusNotFound, err.Error())
				writeProxyError(w, path, err)
				return
			}
		}

		client := &downstream{w: w}
		response, err := runProxyAttempts(r, state, proxyAttemptConfig{
			guard:           guard,
			downstream:      client,
			auth:            auth,
			groupName:       resolveGroupName(r.Context(), state, auth.GroupID),
			path:            path,
			query:           withoutQueryParam(r.URL.RawQuery, "upstream"),
			requestBody:     parsedBody,
			model:           model,
			selector:        selector,
			directSelection: directSelection,
			responseRoute:   route,
			policy:          policy,
			runtimeSettings: runtimeSettings,
		})
		if err != nil {
			// runProxyAttempts 里每条失败路径都会给失败的那次尝试记日志，并写明
			// 对应的状态码。以前守卫没有解除，同一个请求会多出一行，把上游故障
			// 说成客户端断开，控制台分不出两者。
			guard.disarm()
			writeProxyError(w, r.URL.Path, err)
			return
		}
		if response == nil {
			// 没有可转发的结果，原因已经写回给调用方，并记了日志。
			return
		}
		guard.disarm()

		if err := client.deliver(response); err != nil {
			if observer, ok := w.(interface{ recordStreamError(error) }); ok {
				observer.recordStreamError(err)
			}
		}
	}
}

type proxyAttemptConfig struct {
	guard *abortLogGuard
	// downstream 是客户端一侧；还不知道这次尝试能否成功时，流的响应头就先经它
	// 发出去了。
	downstream *downstream
	auth       middleware.DownstreamAuth
	// groupName 只为错误信息解析一次，重试循环不用每次尝试都查。
	groupName       string
	path            string
	query           string // 调用方的查询串，去掉本网关的 ?upstream= 参数
	requestBody     *proxy.RequestBody
	model           *string
	selector        *string
	directSelection *proxy.Selection
	responseRoute   *models.ResponseRoute
	policy          proxy.AutoWeightPolicy
	runtimeSettings models.RuntimeSettings
}

// runProxyAttempts 转发请求，失败就重试，次数不超过设定的上限。
//
// response 和 error 都为 nil，表示没有可转发的结果，拒绝已经写回并记了日志：
//   - 429：候选渠道全部达到限速
//   - 502：候选渠道的请求头都构建不出请求
//   - 503：没有路由
//   - 404、409：接续已存响应时，原来的 Key 不在了，或账号凭证变了
func runProxyAttempts(r *http.Request, state *appstate.State,
	config proxyAttemptConfig) (*proxy.Response, error) {
	w := config.downstream.w
	maxRetries := int(config.runtimeSettings.MaxRetries)
	logBodyMaxBytes := int(config.runtimeSettings.LogBodyMaxBytes)

	var previousUpstreamID *int64
	// lastFailure 先留着，直到知道有没有别的尝试取代它。凡是没返回它就退出的
	// 路径，请求的结局都由守卫写的那一行记录，留着的这个就只算一次尝试。
	var lastFailure *attemptResult
	// streamFailure 是最近一条还没出内容就失败的流。它的响应头已经发出，所以
	// 没有别的渠道能答复时，客户端收到的就是它，连同里面的错误事件。
	var streamFailure *attemptResult
	defer func() {
		for _, held := range []*attemptResult{lastFailure, streamFailure} {
			if held != nil {
				held.retried(state.LogWriter)
			}
		}
	}()
	// replay 以 streamFailure 结束这个请求。
	replay := func() (*proxy.Response, error) {
		failure := streamFailure
		streamFailure = nil
		failure.concluded(state.LogWriter)
		config.guard.disarm()
		return failure.response, nil
	}

	// excluded 收集这个请求接下来不再参与路由的渠道，让重新选择落到其余候选渠道
	// 上，不会又选中它们：限速已满的、以 4xx 拒绝请求的、每把 Key 都遭拒的、
	// 请求头构建失败的，以及流在出内容前就失败的。anyRateLimited 和
	// anyMisconfigured 分别记住有没有限速已满的、请求头构建失败的，没有渠道可选
	// 时据此返回 429 或 502，而不是 503。
	excluded := map[int64]bool{}
	anyRateLimited := false
	anyMisconfigured := false

	// rejected 是以 4xx 答复了这个请求的渠道，但错可能在请求自己。只有之后别的
	// 渠道答复成功，才给它们记失败：那说明拒绝是渠道的问题，不是请求的问题。
	var rejected []models.UpstreamRow

	// refused 是以未授权为由拒绝了这个请求的 Key，本次请求不再试它们。cooling
	// 是剩下的 Key 都因遭拒而在冷却的渠道，等别的渠道都试完才轮到。stay 让下
	// 一次尝试留在刚试过的渠道，换一把 Key。
	refused := map[int64]bool{}
	cooling := map[int64]bool{}
	lastResort := false
	var stay *proxy.Selection

	for attempt := 0; ; attempt++ {
		// 反复选择，直到某个渠道的限速放行这个请求：放行会记下这次请求，拒绝则
		// 排除该渠道。每次拒绝都让候选渠道变少，所以循环必定结束。
		var selected *proxy.Selection
		var prepared *proxy.PreparedRequest
		// upstream 是选中的渠道，用 key 鉴权；key 是这次尝试从该渠道的 Key 里
		// 挑出的那把。
		var upstream models.UpstreamRow
		var key models.UpstreamKey
		stayed := false
		for {
			stayed = stay != nil
			if stayed {
				selected, stay = stay, nil
			} else {
				selected = config.directSelection
				if config.selector == nil {
					var err error
					selected, err = proxy.SelectUpstream(r.Context(), state.DB, state.Routing,
						state.AutoWeight, config.policy, nil, config.model, config.auth.GroupID,
						routingExclusions(excluded, cooling, lastResort))
					if err != nil {
						if streamFailure != nil {
							return replay()
						}
						config.guard.logAndDisarm(500, "upstream selection failed: "+err.Error())
						return nil, err
					}
				} else if selected != nil && excluded[selected.Upstream.ID] {
					// 直接指定渠道时，后面没有别的候选渠道。
					selected = nil
				}
				if selected == nil && !lastResort && len(cooling) > 0 {
					// 只剩 Key 全在冷却的渠道，那就还是用它们。
					lastResort = true
					continue
				}
			}
			if selected == nil {
				break
			}

			upstream, key = selected.Upstream, models.UpstreamKey{}
			if config.responseRoute != nil {
				var available bool
				key, available = responseRouteKey(config.responseRoute, selected)
				if !available {
					config.guard.logAndDisarm(http.StatusNotFound, "response key is no longer available")
					writeProtocolError(w, http.StatusNotFound, config.path,
						"response key is no longer available", "not_found_error")
					return nil, nil
				}
				if key.ID != 0 {
					upstream.APIKey = &key.APIKey
				}
			} else if len(selected.Keys) > 0 {
				picked, benched, ok := state.Keys.Pick(selected.Upstream.ID, selected.Keys, refused)
				if !ok {
					// 它的每把 Key 都拒绝过这个请求了。
					excluded[selected.Upstream.ID] = true
					continue
				}
				// 直接指定渠道时，没有别的渠道可等。
				if benched && !stayed && !lastResort && config.selector == nil {
					cooling[selected.Upstream.ID] = true
					continue
				}
				key = picked
				upstream.APIKey = &key.APIKey
			}

			// 渠道存下的请求头若已构建不出请求，交给它的每个请求都会失败，所以
			// 记一次失败、写日志，然后跳过。以前在这里就结束请求：明明有健康的
			// 渠道可用，却拒绝了请求，还把渠道名告诉了调用方。
			var err error
			downstreamHeaders := r.Header.Clone()
			// net/http 把 Host 单独存放，不在 Header 里。这里把下游请求实际的
			// Host 补进原始请求的快照。
			if r.Host != "" {
				downstreamHeaders.Set("host", r.Host)
			}
			prepared, err = proxy.PrepareRequestWithParsedBody(downstreamHeaders,
				&upstream, r.Method, r.URL.RequestURI(), config.path, config.query,
				selected.ForwardModel, config.requestBody, logBodyMaxBytes)
			if err != nil {
				state.AutoWeight.RecordFailure(selected.Upstream.ID,
					selected.Upstream.AutoWeightEnabled == 1, config.policy)
				config.guard.logAttempt(&selected.Upstream, key, 502, err.Error())
				excluded[selected.Upstream.ID] = true
				anyMisconfigured = true
				continue
			}
			if config.responseRoute != nil && config.responseRoute.CredentialDigest !=
				proxy.ResponseCredentialDigest(&upstream, prepared.ForwardHeaders) {
				config.guard.logAndDisarm(http.StatusConflict, "response account credentials have changed")
				writeProtocolError(w, http.StatusConflict, config.path,
					"response account credentials have changed", "invalid_request_error")
				return nil, nil
			}
			// 同一渠道换一把 Key，用的还是它已经给过的那次放行。
			if stayed || proxy.UpstreamRateLimitAdmits(state.UpstreamRateLimiter, &selected.Upstream) {
				break
			}
			excluded[selected.Upstream.ID] = true
			anyRateLimited = true
		}

		if selected == nil {
			// 没有别的可试了。有响应头已经发出的流，就以它作答；否则用最后一个
			// 缓冲好的失败响应。
			if streamFailure != nil {
				return replay()
			}
			if failure := lastFailure; failure != nil {
				lastFailure = nil
				failure.concluded(state.LogWriter)
				return failure.response, failure.err
			}
			if anyRateLimited {
				// 路由有候选渠道，只是全都拒绝了：请求只是推迟，并非无法路由，
				// 所以答 429，而不是没有路由时的 503。
				config.guard.logAndDisarm(429, "all candidate channels are rate limited")
				writeUpstreamRateLimitRejection(w, config.path)
				return nil, nil
			}
			if anyMisconfigured {
				// 各渠道的失败各有一行，标为已重试；这一行记录请求的结局。
				config.guard.logAndDisarm(http.StatusBadGateway, "no usable upstream channel")
				writeProtocolError(w, http.StatusBadGateway, config.path,
					"no usable upstream channel", "api_error")
				return nil, nil
			}
			reason := noRouteReason(config.selector, config.model, config.groupName)
			config.guard.logAndDisarm(503, reason)
			writeProtocolError(w, http.StatusServiceUnavailable,
				config.path, reason, "upstream_not_configured")
			return nil, nil
		}

		// 马上重试同一个渠道，多半还是同样的状况，所以先按设定停一会儿。换它的
		// 另一把 Key 就不一样了，立即重试。
		if attempt > 0 && !stayed && previousUpstreamID != nil &&
			*previousUpstreamID == selected.Upstream.ID &&
			config.runtimeSettings.SameUpstreamRetryIntervalMs > 0 {
			select {
			case <-r.Context().Done():
				if streamFailure != nil {
					return replay()
				}
				// 在这里记日志，因为没有发起尝试，ProxyRequest 不会替它记。
				config.guard.logAndDisarm(499, "client disconnected during retry backoff")
				return nil, apperr.Upstream("client disconnected during retry backoff")
			case <-time.After(time.Duration(config.runtimeSettings.SameUpstreamRetryIntervalMs) *
				time.Millisecond):
			}
		}

		// 新的尝试有了路由，上一个失败就只是一次尝试，它那一行也按尝试来写。
		if lastFailure != nil && lastFailure != streamFailure {
			lastFailure.retried(state.LogWriter)
		}
		lastFailure = nil

		config.guard.setUpstream(selected.Upstream.ID, selected.Upstream.Name, selected.ForwardModel)
		config.guard.setKey(key)
		config.guard.setPreparedRequest(prepared)

		// 没有得到答复的尝试不自己写日志行，而是交回来：这时还不知道请求是不是
		// 就此结束。
		var held *proxy.LogEntry
		response, err := proxy.ProxyRequest(r.Context(), state.ProxyDeps(), config.policy,
			&upstream, proxy.RequestContext{
				DownstreamTokenID:   config.auth.TokenID,
				DownstreamTokenName: config.auth.TokenName,
				// 成功路径用这个上下文自己构造 LogEntry，守卫里的那份到不了它那里。
				ClientIP:         clientIP(r),
				ClientType:       config.auth.ClientType,
				DeclaredClient:   config.auth.DeclaredClient,
				RequestModel:     config.model,
				ForwardModel:     selected.ForwardModel,
				Method:           r.Method,
				Path:             config.path,
				LogBodyMaxBytes:  logBodyMaxBytes,
				UpstreamKeyID:    key.ID,
				UpstreamKeyName:  key.Name,
				RequestID:        config.guard.requestID,
				RememberResponse: rememberResponseRoute(r, state, config, upstream, key, prepared),
				HoldFailure:      func(entry proxy.LogEntry) { held = &entry },
			}, prepared)

		failed := err != nil || response.Status < 200 || response.Status >= 300

		// 流先扣住，出了内容才放行，这样在那之前出错只算一次失败的尝试，别的渠道
		// 还能接着答复。响应头照旧现在就发。最后一次尝试没有退路，所以不扣住。
		streamFailed := false
		if !failed && response.Streaming() && holdsStream(config.path) &&
			attempt < maxRetries {
			config.downstream.sendHeader(response)
			if !response.Prime(config.downstream.ping) {
				failed, streamFailed = true, true
			}
		}
		if !failed {
			state.Keys.Clear(key.ID)
			for _, upstream := range rejected {
				state.AutoWeight.RecordFailure(upstream.ID, upstream.AutoWeightEnabled == 1,
					config.policy)
			}
			return response, err
		}
		current := &attemptResult{response: response, err: err, held: held}

		// 上游拒绝过的 Key 进入冷却；换渠道之前，先试本渠道的下一把 Key，它可能
		// 没问题。遇到 429，只在冷却期间不用这把 Key；遇到 401 或 403，本次请求
		// 余下的尝试也都不用它。
		if key.ID != 0 && err == nil && proxy.KeyRefused(response.Status) {
			state.Keys.Bench(key.ID, proxy.RetryAfter(response.Headers))
			if response.Status != http.StatusTooManyRequests {
				refused[key.ID] = true
			}
			if config.responseRoute == nil && state.Keys.HasFresh(selected.Keys, refused) {
				stay = selected
			}
		}

		// 客户端已经离开，就不必再试。以前照样重试，为一个没人在等的请求又消耗
		// 别的渠道的限速次数，还多写一行日志，断开一次可能留下好几条 499。
		if attempt >= maxRetries || r.Context().Err() != nil {
			if streamFailure != nil && !streamFailed {
				// 客户端已经拿到流的响应头，这个答复没法接在后面。
				current.retried(state.LogWriter)
				return replay()
			}
			current.concluded(state.LogWriter)
			return response, err
		}

		switch {
		case streamFailed:
			// 本次请求不再用它。流的失败如果该怪渠道，出现的时候就已经记过了。
			excluded[selected.Upstream.ID] = true
			if streamFailure != nil {
				streamFailure.retried(state.LogWriter)
			}
			streamFailure = current
		case stay == nil && err == nil && !proxy.IsChannelFault(response.Status):
			// 再问一次，渠道也会同样拒绝，除非接下来换它的另一把 Key。
			excluded[selected.Upstream.ID] = true
			rejected = append(rejected, selected.Upstream)
		}

		upstreamID := selected.Upstream.ID
		previousUpstreamID = &upstreamID
		// 失败的响应已经读进内存，连接也由 ProxyRequest 释放了。这里完整留下它：
		// 如果没有渠道可试，调用方收到的就是它，连同里面的错误说明。
		lastFailure = current
	}
}

// routingExclusions 是选择时跳过的渠道：本次请求已排除的；若还有其他渠道，也
// 包括 Key 全在冷却的。
func routingExclusions(excluded, cooling map[int64]bool, lastResort bool) map[int64]bool {
	if lastResort || len(cooling) == 0 {
		return excluded
	}
	merged := make(map[int64]bool, len(excluded)+len(cooling))
	for id := range excluded {
		merged[id] = true
	}
	for id := range cooling {
		merged[id] = true
	}
	return merged
}

// withoutQueryParam 从原始查询串里去掉一个参数，其余部分保持调用方写的原样。
func withoutQueryParam(rawQuery, name string) string {
	if rawQuery == "" {
		return ""
	}
	parts := strings.Split(rawQuery, "&")
	kept := parts[:0]
	for _, part := range parts {
		key, _, _ := strings.Cut(part, "=")
		if unescaped, err := url.QueryUnescape(key); err == nil && unescaped == name {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, "&")
}

// attemptResult 是一次失败的尝试，先留着，直到知道有没有别的尝试取代它。
type attemptResult struct {
	response *proxy.Response
	err      error
	// held 是没得到答复的尝试的日志行。得到答复的，日志行由 response 带着，在
	// 正文关闭时写出。
	held *proxy.LogEntry
	// settled 保证只认第一次判定。
	settled bool
}

// retried 写下这次尝试，标明已有别的尝试取代它。
func (a *attemptResult) retried(writer *proxy.LogWriter) {
	if a.settled {
		return
	}
	a.settled = true
	if a.held != nil {
		a.held.Retried = true
		writer.Schedule(*a.held)
	}
	if a.response != nil {
		a.response.Retry()
	}
}

// concluded 把这次尝试写成请求的结局。有响应的，日志行由交付并关闭响应的一方写。
func (a *attemptResult) concluded(writer *proxy.LogWriter) {
	if a.settled {
		return
	}
	a.settled = true
	if a.held != nil {
		writer.Schedule(*a.held)
	}
}

// downstream 是一次转发答复里客户端的一侧。
//
// 流一到就发响应头，和以前一样，但正文要扣住，出了内容才放行：在那之前失败的
// 尝试会换一个渠道重试。响应头只能发一次，所以后面的尝试接着它打开的流继续。
type downstream struct {
	w          http.ResponseWriter
	headerSent bool
	lastPing   time.Time
}

// sendHeader 写出响应的状态码和响应头，只有第一次调用有效。
func (d *downstream) sendHeader(response *proxy.Response) {
	if d.headerSent {
		return
	}
	d.headerSent = true

	header := d.w.Header()
	for name, value := range response.Headers {
		if containsFold(hopByHopResponseHeaders, name) {
			continue
		}
		header.Set(name, value)
	}
	d.w.WriteHeader(response.Status)
	d.flush()
}

// ping 让扣住的流所在的连接保持活动，每秒最多一次。所有客户端的解析器都会跳过
// SSE 注释行，这里发的是 ": waiting for the upstream\n\n"。
func (d *downstream) ping() {
	if time.Since(d.lastPing) < time.Second {
		return
	}
	d.lastPing = time.Now()
	if _, err := io.WriteString(d.w, ": waiting for the upstream\n\n"); err == nil {
		d.flush()
	}
}

func (d *downstream) flush() {
	if flusher, ok := d.w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// deliver 把上游响应转给下游，到多少发多少，SSE 正文不会积在缓冲里。
func (d *downstream) deliver(response *proxy.Response) error {
	defer response.Body.Close()
	d.sendHeader(response)

	buffer := make([]byte, 32*1024)
	for {
		read, err := response.Body.Read(buffer)
		if read > 0 {
			if _, writeErr := d.w.Write(buffer[:read]); writeErr != nil {
				return writeErr
			}
			d.flush()
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// holdsStream 判断这个路径上的流是否要等出了内容才交给客户端。文本生成要等；
// 图像流大部分是图像数据，扣住只会徒增延迟。
func holdsStream(path string) bool {
	switch path {
	case "chat/completions", "completions", "responses", "messages":
		return true
	}
	return false
}

// AggregateModelIDs 从已启用的渠道配置里收集不重复的模型 id，取自模型名称和模型
// 映射的键。
func AggregateModelIDs(upstreams []models.UpstreamRow) []string {
	unique := map[string]bool{}

	for _, upstream := range upstreams {
		var names []string
		if err := json.Unmarshal([]byte(upstream.ModelNames), &names); err == nil {
			for _, name := range names {
				if trimmed := strings.TrimSpace(name); trimmed != "" {
					unique[trimmed] = true
				}
			}
		}

		var mappings map[string]json.RawMessage
		if err := json.Unmarshal([]byte(upstream.ModelMappings), &mappings); err == nil {
			for key := range mappings {
				if trimmed := strings.TrimSpace(key); trimmed != "" {
					unique[trimmed] = true
				}
			}
		}
		// 有意忽略 model_prefixes：前缀无法展开成具体的 id。
	}

	ids := make([]string, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// OpenAIModelsListResponse 按 OpenAI 的列表格式输出 id。
func OpenAIModelsListResponse(ids []string) json.RawMessage {
	data := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]any{
			"id":       id,
			"object":   "model",
			"created":  0,
			"owned_by": "wildtoken",
		})
	}
	encoded, err := json.Marshal(map[string]any{"object": "list", "data": data})
	if err != nil {
		return json.RawMessage(`{"object":"list","data":[]}`)
	}
	return encoded
}

// resolveEnabledUpstreamForModels 解析指定的渠道，调用方的分组用不到的就拒绝，
// 这样没法借这个参数枚举其他分组。
func resolveEnabledUpstreamForModels(ctx context.Context, state *appstate.State,
	selector string, groupID int64) (models.UpstreamRow, error) {
	reachable := func(upstream models.UpstreamRow) (bool, error) {
		// 归档的渠道不参与路由，所以也不列出模型。
		if upstream.Enabled != 1 || upstream.Archived != 0 {
			return false, nil
		}
		groupIDs, err := db.ListUpstreamGroupIDs(ctx, state.DB, upstream.ID)
		if err != nil {
			return false, err
		}
		for _, candidate := range groupIDs {
			if candidate == groupID {
				return true, nil
			}
		}
		return false, nil
	}

	if id, err := strconv.ParseInt(selector, 10, 64); err == nil {
		upstream, ok, err := db.GetUpstream(ctx, state.DB, id)
		if err != nil {
			return models.UpstreamRow{}, err
		}
		if ok {
			allowed, err := reachable(upstream)
			if err != nil {
				return models.UpstreamRow{}, err
			}
			if allowed {
				return upstream, nil
			}
		}
	}

	upstream, ok, err := db.GetUpstreamByName(ctx, state.DB, selector)
	if err != nil {
		return models.UpstreamRow{}, err
	}
	if ok {
		allowed, err := reachable(upstream)
		if err != nil {
			return models.UpstreamRow{}, err
		}
		if allowed {
			return upstream, nil
		}
	}

	// 错误信息不区分「不存在」和「不在你的分组」，这样没法借这个参数试探其他分组。
	return models.UpstreamRow{}, apperr.NotFound("upstream not found or disabled: " + selector)
}

// ListModelsHandler 处理 GET /v1/models，汇总调用方分组可用渠道的模型列表。
//
// 可以用 X-WildToken-Upstream 或 ?upstream= 限定为一个渠道（名称或 id）。限定
// 后的响应不走缓存；model_prefixes 从不展开成具体的 id。
func ListModelsHandler(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, ok := middleware.DownstreamAuthFrom(r.Context())
		if !ok {
			writeProtocolError(w, http.StatusUnauthorized, r.URL.Path,
				"Incorrect API key provided", "invalid_api_key")
			return
		}

		if selector := upstreamSelector(r); selector != nil {
			upstream, err := resolveEnabledUpstreamForModels(r.Context(), state,
				*selector, auth.GroupID)
			if err != nil {
				apperr.WriteError(w, err)
				return
			}
			writeRawJSON(w, OpenAIModelsListResponse(filterAllowedModelIDs(
				AggregateModelIDs([]models.UpstreamRow{upstream}), auth.AllowedModels)))
			return
		}

		// 缓存按分组保存，而同一分组的令牌可以有不同的白名单，所以受限的令牌
		// 绕过缓存。
		if len(auth.AllowedModels) > 0 {
			upstreams, err := db.ListEnabledUpstreamsInGroup(r.Context(), state.DB, auth.GroupID)
			if err != nil {
				apperr.WriteError(w, err)
				return
			}
			writeRawJSON(w, OpenAIModelsListResponse(
				filterAllowedModelIDs(AggregateModelIDs(upstreams), auth.AllowedModels)))
			return
		}

		if cached := state.ModelsCache.Get(auth.GroupID); cached != nil {
			writeRawJSON(w, cached)
			return
		}

		revision := state.ModelsCache.Revision()
		upstreams, err := db.ListEnabledUpstreamsInGroup(r.Context(), state.DB, auth.GroupID)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		response := OpenAIModelsListResponse(AggregateModelIDs(upstreams))

		// 另一个同时未命中的请求可能已经填好缓存。
		if cached := state.ModelsCache.Get(auth.GroupID); cached != nil {
			writeRawJSON(w, cached)
			return
		}
		state.ModelsCache.Set(auth.GroupID, response, revision)
		writeRawJSON(w, response)
	}
}

func writeRawJSON(w http.ResponseWriter, body json.RawMessage) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func containsFold(list []string, name string) bool {
	for _, entry := range list {
		if strings.EqualFold(entry, name) {
			return true
		}
	}
	return false
}

// resolveGroupName 读取分组名，供错误信息使用，行已不在时退回用 id。它不影响
// 路由，只是给出称呼。
func resolveGroupName(ctx context.Context, state *appstate.State, groupID int64) string {
	group, ok, err := db.GetGroup(ctx, state.DB, groupID)
	if err != nil || !ok {
		return "#" + strconv.FormatInt(groupID, 10)
	}
	return group.Name
}
