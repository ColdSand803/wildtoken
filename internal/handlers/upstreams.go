package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/proxy"
)

// 控制台代管理员发出的请求所用的客户端类型。
//
// 它们和真实的下游客户端共用一列，没有单独设列，日志页的客户端筛选因此直接就能
// 用。downstream_token_id 为空也能标出它们，但删除令牌时这一列会清空（ON DELETE
// SET NULL），当不了可靠的标记。
//
// 日志页把这几种类型单独分成一组，清单在 web/src/clientTypes.ts，由
// tests/console-probe-logging.test.mjs 保证和这里一致。
const (
	probeModelTest   = "model-test"
	probeChannelTest = "channel-test"
	probeModelList   = "model-list"
	probeBalance     = "balance"
)

// buildProbeURL 拼接上游 URL 的规则和转发流量一致。
func buildProbeURL(baseURL, path, query string) string {
	base := strings.TrimRight(baseURL, "/")
	suffix := strings.TrimLeft(path, "/")
	target := base + "/v1/" + suffix
	if strings.HasSuffix(base, "/v1") {
		target = base + "/" + suffix
	}
	if query != "" {
		target += "?" + query
	}
	return target
}

// applyRuntimeHealth 为列表里的渠道填上实时健康字段。
func applyRuntimeHealth(state *appstate.State, policy proxy.AutoWeightPolicy, item *models.UpstreamOut) {
	health := state.AutoWeight.Snapshot(item.ID, item.Weight, item.AutoWeightEnabled, policy)
	item.RuntimeHealthScore = health.Score
	item.EffectiveWeight = health.EffectiveWeight
	item.HealthRecoveryRemainingSeconds = health.RecoveryRemainingSeconds
}

// parseExtraHeaders 解码渠道存下的请求头覆盖表。
func parseExtraHeaders(stored string) (map[string]string, error) {
	overrides := map[string]string{}
	if err := json.Unmarshal([]byte(stored), &overrides); err != nil {
		return nil, apperr.BadRequest("channel Header override JSON is invalid: " + err.Error())
	}
	return overrides, nil
}

// parseJSONArray 解码存着列表的列。失败时写明列名，管理员才知道坏的是哪一列，而
// 不只是「有东西坏了」。
func parseJSONArray(stored, column string) ([]string, error) {
	values := []string{}
	if err := json.Unmarshal([]byte(stored), &values); err != nil {
		return nil, apperr.BadRequest("channel " + column + " JSON is invalid: " + err.Error())
	}
	return values, nil
}

// parseJSONMap 解码存着映射的列。
func parseJSONMap(stored, column string) (map[string]string, error) {
	values := map[string]string{}
	if err := json.Unmarshal([]byte(stored), &values); err != nil {
		return nil, apperr.BadRequest("channel " + column + " JSON is invalid: " + err.Error())
	}
	return values, nil
}

// validateOverrides 检查管理员填写的请求头覆盖，在保存和表单预览时用。
//
// accept-encoding 只在这里拒绝，不放进 proxy.ValidateHeaderOverrides：早先存了这
// 一项的渠道，转发时只是忽略它，照常工作。
func validateOverrides(overrides map[string]string) error {
	if err := proxy.ValidateHeaderOverrides(overrides); err != nil {
		return apperr.BadRequest(err.Error())
	}
	for name := range overrides {
		if strings.EqualFold(name, "accept-encoding") {
			return apperr.BadRequest("Header accept-encoding cannot be overridden: " +
				"the gateway reads responses uncompressed")
		}
	}
	return nil
}

// storedOverrides 读出渠道存下的请求头覆盖，供探测使用。规则和转发时一样：转发会
// 拒绝的，探测也不发；accept-encoding 只是忽略，不算错。
func storedOverrides(row *models.UpstreamRow) (map[string]string, error) {
	overrides, err := parseExtraHeaders(row.ExtraHeaders)
	if err != nil {
		return nil, err
	}
	if err := proxy.ValidateHeaderOverrides(overrides); err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return overrides, nil
}

// buildChannelRequestHeaders 为渠道相关的管理请求组装请求头，优先级和正常转发
// 一致：先放生成的渠道凭证，最后应用配置的覆盖。
func buildChannelRequestHeaders(headers map[string]string, apiKey *string,
	overrides map[string]string) map[string]string {
	if headers == nil {
		headers = map[string]string{}
	}
	if apiKey != nil && *apiKey != "" {
		headers["authorization"] = "Bearer " + *apiKey
	}
	// 管理端的探测没有下游请求可参照，所以跳过引用客户端请求头的占位符，固定
	// 值的覆盖照常应用。
	proxy.ApplyHeaderOverrides(headers, overrides, nil)
	return headers
}

// buildProtocolRequestHeaders 组装推理探测的请求头，和转发同一协议时发出的一致。
//
// Messages API 用 x-api-key 接收 Key。以前按 Bearer 令牌发送，原生 Anthropic
// 渠道转发正常，测试却会失败。
func buildProtocolRequestHeaders(protocol, model string, apiKey *string,
	overrides map[string]string) map[string]string {
	headers := protocolHeaders(protocol, model)
	if protocol != "messages" {
		return buildChannelRequestHeaders(headers, apiKey, overrides)
	}
	if apiKey != nil && *apiKey != "" {
		headers["x-api-key"] = *apiKey
	}
	proxy.ApplyHeaderOverrides(headers, overrides, nil)
	return headers
}

func randomProbeID() string {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "wildtoken-probe"
	}
	return base64.RawURLEncoding.EncodeToString(bytes)
}

// codexModelTestHeaders 复现 Codex TUI 发送的请求头，让按客户端指纹放行的渠道在
// 测试和实际使用时表现一致。
func codexModelTestHeaders() map[string]string {
	requestID := randomProbeID()
	turnMetadata, err := json.Marshal(map[string]string{
		"installation_id": requestID, "session_id": requestID, "thread_id": requestID,
		"turn_id": requestID, "window_id": requestID,
	})
	if err != nil {
		turnMetadata = []byte("{}")
	}
	return map[string]string{
		"accept":                "text/event-stream",
		"accept-encoding":       "identity",
		"content-type":          "application/json",
		"originator":            "codex-tui",
		"session-id":            requestID,
		"thread-id":             requestID,
		"user-agent":            "codex-tui/0.144.1 (Fedora 44.0.0; x86_64) xterm-256color (codex-tui; 0.144.1)",
		"x-client-request-id":   requestID,
		"x-codex-beta-features": "memories,remote_compaction_v2",
		"x-codex-turn-metadata": string(turnMetadata),
		"x-codex-window-id":     requestID + ":0",
	}
}

// claudeCLIModelTestHeaders 复现 Claude Code CLI 发送的请求头。
//
// 模型名的 [1m] 后缀是 CLI 给 1M 上下文窗口起的别名，CLI 会把它换成对应的 beta
// 头，测试也照做。
func claudeCLIModelTestHeaders(model string) map[string]string {
	betas := "claude-code-20250219,interleaved-thinking-2025-05-14," +
		"mid-conversation-system-2026-04-07,effort-2025-11-24"
	if strings.Contains(strings.ToLower(model), "[1m]") {
		betas += ",context-1m-2025-08-07"
	}
	return map[string]string{
		"accept":          "application/json",
		"accept-encoding": "identity",
		"anthropic-beta":  betas,
		"anthropic-dangerous-direct-browser-access": "true",
		"anthropic-version":                         "2023-06-01",
		"content-type":                              "application/json",
		"user-agent":                                "claude-cli/2.1.216 (external, cli)",
		"x-app":                                     "cli",
		"x-claude-code-session-id":                  randomProbeID(),
		"x-stainless-arch":                          "x64",
		"x-stainless-lang":                          "js",
		"x-stainless-os":                            "Linux",
		"x-stainless-package-version":               "0.94.0",
		"x-stainless-retry-count":                   "0",
		"x-stainless-runtime":                       "node",
		"x-stainless-runtime-version":               "v26.3.0",
		"x-stainless-timeout":                       "600",
	}
}

// protocolHeaders 是某个协议的参考客户端发送的请求头，让按客户端请求头区别
// 对待的渠道表现得和实际使用时一样。
func protocolHeaders(protocol, model string) map[string]string {
	switch protocol {
	case "responses":
		return codexModelTestHeaders()
	case "messages":
		return claudeCLIModelTestHeaders(model)
	default:
		return map[string]string{"content-type": "application/json"}
	}
}

// stripContext1MSuffix 去掉模型 id 末尾的 [1m] 别名。claudeCLIModelTestHeaders
// 决定带不带 beta 头时，看的仍是填写时的模型名，所以别名照样生效，发给上游的 id
// 则不带后缀。
func stripContext1MSuffix(model string) string {
	if suffix := strings.ToLower(model[max(0, len(model)-4):]); suffix == "[1m]" {
		return model[:len(model)-4]
	}
	return model
}

// extractModelIDs 从各家提供商返回的几种格式里读取模型 id。
func extractModelIDs(payload json.RawMessage) []string {
	var source []json.RawMessage

	var object map[string]json.RawMessage
	if err := json.Unmarshal(payload, &object); err == nil {
		for _, key := range []string{"data", "models"} {
			if raw, present := object[key]; present {
				if json.Unmarshal(raw, &source) == nil {
					break
				}
			}
		}
	} else if err := json.Unmarshal(payload, &source); err != nil {
		return nil
	}

	seen := map[string]bool{}
	ids := []string{}
	for _, item := range source {
		var id string
		if err := json.Unmarshal(item, &id); err != nil {
			var entry struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(item, &entry); err != nil {
				continue
			}
			id = entry.ID
		}
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// consoleProbe 是控制台代管理员向外发出的一个请求。
type consoleProbe struct {
	clientType string
	method     string
	url        string
	headers    map[string]string
	body       json.RawMessage
	// upstreamID 和 upstreamName 在渠道表单的预览里为空：预览探测的是表单里填的
	// base URL，不一定和存着的渠道一样。
	upstreamID   *int64
	upstreamName *string
	// keyID 和 keyName 指明探测用哪把渠道 Key 鉴权，供日志行使用；没有可写的
	// Key 时为 0 和 ""。
	keyID   int64
	keyName string
	// model 只有模型测试和调试页才带。
	model *string
	// onResponse 和 onChunk 若有设置，响应一到就会收到：调试页靠它们逐块转发
	// 流式答复，不必等整个正文到齐。两者都不影响日志记录的内容。
	onResponse func(status int, headers map[string]string)
	onChunk    func(chunk []byte)
}

type probeOutcome struct {
	status int
	// headers 没有脱敏，供自己拼预览的调用方使用。写进日志的那份由响应快照脱敏。
	headers map[string]string
	body    string
}

// probeLogPath 取出探测 URL 的路径部分，用于日志的路径列。
//
// URL 解析不了时退回用整个 URL：日志行里的路径古怪一点，也好过没有。
func probeLogPath(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Path == "" {
		return rawURL
	}
	return parsed.Path
}

// sendAndLogProbe 执行一次控制台探测，并记入请求日志。
//
// 传输失败也记，没有状态码，附上错误。不记的话，漏掉的恰恰是最值得留下记录的
// 情况：渠道根本连不上。
func sendAndLogProbe(ctx context.Context, state *appstate.State, probe consoleProbe,
	timeout time.Duration) (probeOutcome, error) {
	logBodyMaxBytes := int(state.Runtime.Get().LogBodyMaxBytes)
	requestSnapshot := proxy.SnapshotRequest(probe.method, probe.url, probe.headers,
		probe.body, logBodyMaxBytes)

	newEntry := func() proxy.LogEntry {
		return proxy.LogEntry{
			Method:            probe.method,
			Path:              probeLogPath(probe.url),
			ClientType:        &probe.clientType,
			UpstreamID:        probe.upstreamID,
			UpstreamName:      probe.upstreamName,
			UpstreamKeyID:     probe.keyID,
			UpstreamKeyName:   probe.keyName,
			Model:             probe.model,
			RequestModel:      probe.model,
			UpstreamModel:     probe.model,
			DownstreamRequest: requestSnapshot,
			UpstreamRequest:   requestSnapshot,
		}
	}

	// 限制的是没有数据的时长，和转发流量一样：每来一个数据块就重新计时。以前给
	// 整次交互设截止时间，调试页的流跑得久就会中断，而转发时同样的流能跑完。
	requestCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(timeout, func() {
		cancel(fmt.Errorf("upstream sent nothing for %s", timeout))
	})
	defer idle.Stop()

	var bodyReader io.Reader
	if probe.body != nil {
		bodyReader = bytes.NewReader(probe.body)
	}
	request, err := http.NewRequestWithContext(requestCtx, probe.method, probe.url, bodyReader)
	if err != nil {
		return probeOutcome{}, err
	}
	for name, value := range probe.headers {
		request.Header.Set(name, value)
	}

	startedAt := time.Now()
	response, err := state.HTTPClient.Do(request)
	if err != nil {
		err = probeError(ctx, requestCtx, err)
		entry := newEntry()
		entry.DurationMs = durationMs(startedAt)
		message := err.Error()
		entry.Error = &message
		state.LogWriter.Schedule(entry)
		return probeOutcome{}, err
	}
	defer response.Body.Close()

	status := response.StatusCode
	statusCode := int32(status)
	headers := map[string]string{}
	for name, values := range response.Header {
		if len(values) > 0 {
			headers[strings.ToLower(name)] = values[0]
		}
	}

	if probe.onResponse != nil {
		probe.onResponse(status, headers)
	}

	reader := progressReader{Reader: response.Body, onRead: func() { idle.Reset(timeout) }}
	var body []byte
	if probe.onChunk != nil {
		body, err = readProbeChunks(reader, probe.onChunk)
	} else {
		body, err = io.ReadAll(io.LimitReader(reader, maxProbeResponseBytes))
	}
	if err != nil {
		err = probeError(ctx, requestCtx, err)
		entry := newEntry()
		entry.StatusCode = &statusCode
		entry.DurationMs = durationMs(startedAt)
		message := err.Error()
		entry.Error = &message
		state.LogWriter.Schedule(entry)
		return probeOutcome{}, err
	}

	// 只有推理探测才会有 token 用量。对模型列表或账单载荷做提取，可能把不相干的
	// 数字当成用量，而这些行会计入看板的 token 总量。
	var usage proxy.TokenUsage
	if probe.model != nil {
		usage = proxy.ExtractUsage(body, headers["content-type"])
	}
	// 生成的图像存成文件，日志只留路径。图像生成正是在模型测试和调试页里试用的，
	// 所以这条路径和转发一样需要这样处理。
	responseSnapshot := proxy.SnapshotResponse(status, headers, state.Images.Rewrite(body), logBodyMaxBytes)

	entry := newEntry()
	entry.StatusCode = &statusCode
	entry.DurationMs = durationMs(startedAt)
	entry.PromptTokens = usage.PromptTokens
	entry.CompletionTokens = usage.CompletionTokens
	entry.TotalTokens = usage.TotalTokens
	entry.PromptCachedTokens = usage.PromptCachedTokens
	entry.CacheCreationTokens = usage.CacheCreationTokens
	entry.CompletionReasoningTokens = usage.CompletionReasoningTokens
	entry.UpstreamResponse = responseSnapshot
	entry.DownstreamResponse = responseSnapshot
	state.LogWriter.Schedule(entry)

	return probeOutcome{status: status, headers: headers, body: string(body)}, nil
}

// progressReader 每读到数据就通知一次。
type progressReader struct {
	io.Reader
	onRead func()
}

func (r progressReader) Read(buffer []byte) (int, error) {
	count, err := r.Reader.Read(buffer)
	if count > 0 {
		r.onRead()
	}
	return count, err
}

// probeError 在探测因空闲超时而结束时点明原因。HTTP 客户端只会说请求已取消，
// 看上去像是管理员自己放弃了。
func probeError(parent, request context.Context, err error) error {
	if parent.Err() != nil {
		return err
	}
	if cause := context.Cause(request); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

// readProbeChunks 每收到一个数据块就交给 onChunk，并留下前
// maxProbeResponseBytes 字节供日志使用。超出之后，调用方照样收到余下的内容：
// 为了保护日志快照而截断调试流，反而会藏起正在调试的答复。
func readProbeChunks(body io.Reader, onChunk func([]byte)) ([]byte, error) {
	var kept []byte
	buffer := make([]byte, 32<<10)
	for {
		count, err := body.Read(buffer)
		if count > 0 {
			chunk := buffer[:count]
			onChunk(chunk)
			if room := maxProbeResponseBytes - len(kept); room > 0 {
				kept = append(kept, chunk[:min(room, count)]...)
			}
		}
		if err == io.EOF {
			return kept, nil
		}
		if err != nil {
			return kept, err
		}
	}
}

func durationMs(startedAt time.Time) *int32 {
	measured := int32(time.Since(startedAt).Milliseconds())
	return &measured
}

// probeTimeout 用渠道的超时限制探测，最短不低于一秒。
//
// 零表示「用服务默认值」，和转发时的含义一致。以前把它当成一秒的下限，导入的
// 渠道测试时只有一秒的答复时间，转发流量却有五分钟。
func probeTimeout(state *appstate.State, seconds float64) time.Duration {
	if seconds <= 0 {
		seconds = state.EffectiveUpstreamTimeoutSeconds()
	}
	return time.Duration(max(seconds, 1.0) * float64(time.Second))
}

// billingUsageRange 是用量探测向提供商查询的时间范围。
//
// 本意是查「全部」，而接口只能用日期范围表达。以前写死了一对日期，终点在
// 2099 年，看上去像有人选定的日期，而不是没有终点；如果程序活过了猜测的这一年，
// 还会悄悄开始漏掉用量。让终点跟着今天走，含义清楚，也不会过期。
func billingUsageRange() string {
	const billingEpoch = "2020-01-01"
	return "start_date=" + billingEpoch +
		"&end_date=" + time.Now().AddDate(0, 0, 1).Format(time.DateOnly)
}

// redactHeaderPreview 在给控制台看的预览里隐去凭证的值。
func redactHeaderPreview(headers map[string]string) map[string]string {
	preview := make(map[string]string, len(headers))
	for name, value := range headers {
		if proxy.IsSensitiveHeaderName(name) {
			preview[name] = "[redacted]"
			continue
		}
		preview[name] = value
	}
	return preview
}

// maxProbeResponseBytes 限制一次探测从上游读回多少内容。调试页逐块转给控制台的
// 部分不受它限制，见 readProbeChunks。
//
// 探测由控制台上的一次点击触发，读回的正文只用来取模型列表、余额、用量和一段预
// 览。以前不设上限，点一下就可能把上游的整个响应读进内存。预览接口的 base URL
// 直接来自表单，触发它甚至不需要先保存渠道。
const maxProbeResponseBytes = 8 << 20

// truncateRunes 截短预览字符串，不会把一个字符切成两半。
//
// 它逐个字符遍历，不先转换：把整个值转成 rune 切片等于多出一份四倍大的副本，而
// 这时还没发现它长得显示不下。
func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for index := range value {
		count++
		if count > limit {
			return value[:index]
		}
	}
	return value
}

// AdminListUpstreams 返回所有渠道及其实时健康状况。
func AdminListUpstreams(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := db.ListUpstreams(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		policy := state.AutoWeightPolicy()
		for i := range items {
			applyRuntimeHealth(state, policy, &items[i])
		}
		apperr.WriteJSON(w, http.StatusOK, items)
	}
}

// AdminGetUpstream 返回一个渠道，Key 只给名称和状态，不给值。
func AdminGetUpstream(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		row, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		health := state.AutoWeight.Snapshot(row.ID, row.Weight,
			row.AutoWeightEnabled == 1, state.AutoWeightPolicy())

		// 解析失败要报错，不能吞掉。控制台用这个响应填充编辑表单，以前把损坏的
		// 列解码成空列表，渠道看上去就没有模型；保存这张表单又把空值写了回去，
		// 管理员本来要查看的路由配置就这样毁了。
		modelNames, err := parseJSONArray(row.ModelNames, "model_names")
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		modelPrefixes, err := parseJSONArray(row.ModelPrefixes, "model_prefixes")
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		modelMappings, err := parseJSONMap(row.ModelMappings, "model_mappings")
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		effortMappings, err := parseJSONMap(row.EffortMappings, "effort_mappings")
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 只解码，不检查内容：早先的规则放进来、现在通不过的覆盖也要显示出来，
		// 管理员才能在表单里改掉。
		extraHeaders, err := parseExtraHeaders(row.ExtraHeaders)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 控制台用这个响应填充编辑表单。缺了所属分组的列表，会读成「没有分组」，
		// 表单退回默认分组，保存时就悄悄丢掉渠道真正的分组。
		groupIDs, err := db.ListUpstreamGroupIDs(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		keys, err := upstreamKeysOut(r.Context(), state, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		apperr.WriteJSON(w, http.StatusOK, models.UpstreamDetailOut{
			GroupIDs:                       groupIDs,
			ID:                             row.ID,
			Name:                           row.Name,
			BaseURL:                        row.BaseURL,
			Keys:                           keys,
			APIKeySet:                      row.KeyCount > 0,
			ModelNames:                     modelNames,
			ModelPrefixes:                  modelPrefixes,
			ModelMappings:                  modelMappings,
			EffortMappings:                 effortMappings,
			Priority:                       row.Priority,
			Weight:                         row.Weight,
			AutoWeightEnabled:              row.AutoWeightEnabled == 1,
			Enabled:                        row.Enabled == 1,
			ExtraHeaders:                   extraHeaders,
			TimeoutSeconds:                 row.TimeoutSeconds,
			RateLimit:                      row.RateLimit,
			CreatedAt:                      row.CreatedAt,
			UpdatedAt:                      row.UpdatedAt,
			RuntimeHealthScore:             health.Score,
			EffectiveWeight:                health.EffectiveWeight,
			HealthRecoveryRemainingSeconds: health.RecoveryRemainingSeconds,
			Archived:                       row.Archived == 1,
			EnabledBeforeArchive:           db.EnabledBeforeArchive(&row),
		})
	}
}

// AdminCreateUpstream 新建渠道，已有同名渠道时覆盖它。
func AdminCreateUpstream(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		input := models.DefaultUpstreamIn()
		if err := decodeJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		input.Normalize()
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}
		if err := validateOverrides(input.ExtraHeaders); err != nil {
			apperr.WriteError(w, err)
			return
		}

		created, err := db.CreateUpstream(r.Context(), state.DB, &input)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()
		state.AutoWeight.Reset(created.ID)
		applyRuntimeHealth(state, state.AutoWeightPolicy(), &created)
		apperr.WriteJSON(w, http.StatusCreated, created)
	}
}

// AdminUpdateUpstream 整体替换渠道的配置。
func AdminUpdateUpstream(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		// 读一次，解码两次：先看写了哪些键，再取它们的值。
		var body json.RawMessage
		if err := decodeJSON(w, r, &body); err != nil {
			apperr.WriteError(w, err)
			return
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			apperr.WriteError(w, apperr.BadRequest("invalid request body: "+err.Error()))
			return
		}
		// PUT 会替换整个渠道，缺的字段没有可沿用的值，所以直接拒绝，不用默认值填补。
		if missing := models.MissingUpstreamFields(fields); len(missing) > 0 {
			apperr.WriteError(w, apperr.BadRequest("missing fields: "+strings.Join(missing, ", ")))
			return
		}
		input := models.UpstreamUpdate{UpstreamIn: models.DefaultUpstreamIn()}
		if err := json.Unmarshal(body, &input); err != nil {
			apperr.WriteError(w, apperr.BadRequest("invalid request body: "+err.Error()))
			return
		}
		input.Normalize()
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}
		if err := validateOverrides(input.ExtraHeaders); err != nil {
			apperr.WriteError(w, err)
			return
		}

		existing, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		updated, err := db.UpdateUpstream(r.Context(), state.DB, id, &input)
		if err != nil {
			// 改名撞上别的渠道，和它冲突。
			if isUniqueViolation(err) {
				apperr.WriteError(w, apperr.BadRequest("upstream name already exists"))
				return
			}
			apperr.WriteError(w, err)
			return
		}

		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()
		// 开关自动权重或重新启用渠道时，清掉它在原先配置下积累的健康状况。
		enabledInput := int64(0)
		if input.AutoWeightEnabled {
			enabledInput = 1
		}
		if existing.AutoWeightEnabled != enabledInput || (existing.Enabled == 0 && input.Enabled) {
			state.AutoWeight.Reset(id)
		}
		applyRuntimeHealth(state, state.AutoWeightPolicy(), &updated)
		apperr.WriteJSON(w, http.StatusOK, updated)
	}
}

// AdminSetUpstreamEnabled 启用或停用渠道。
func AdminSetUpstreamEnabled(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.UpstreamEnabledIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		enabled, err := input.Value()
		if err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		existing, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		} else if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}
		// 以前直接写入，渠道会变成既归档又启用，等取消归档时，又用归档前的状态
		// 把它覆盖掉。
		if existing.Archived == 1 {
			apperr.WriteError(w, apperr.BadRequest("an archived channel cannot be switched; restore it first"))
			return
		}

		updated, err := db.SetUpstreamEnabled(r.Context(), state.DB, id, enabled)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()
		// 重新启用的渠道从头积累健康状况，不沿用管理员停用它时的。
		if enabled {
			state.AutoWeight.Reset(id)
		}
		applyRuntimeHealth(state, state.AutoWeightPolicy(), &updated)
		apperr.WriteJSON(w, http.StatusOK, updated)
	}
}

// AdminSetUpstreamArchived 把渠道归档，使它不参与路由，或者恢复它。
//
// 它会改变哪些渠道可以路由，所以要像 SetUpstreamEnabled 那样让缓存失效。健康
// 状况则无条件重置：搁置了一周的渠道，回来时不该还带着离开前积累的失败。
func AdminSetUpstreamArchived(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.UpstreamArchivedIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		archived, err := input.Value()
		if err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		if _, found, err := db.GetUpstream(r.Context(), state.DB, id); err != nil {
			apperr.WriteError(w, err)
			return
		} else if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		updated, err := db.SetUpstreamArchived(r.Context(), state.DB, id, archived)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()
		state.AutoWeight.Reset(id)
		applyRuntimeHealth(state, state.AutoWeightPolicy(), &updated)
		apperr.WriteJSON(w, http.StatusOK, updated)
	}
}

// AdminSetUpstreamPriority 修改渠道的路由优先级。
func AdminSetUpstreamPriority(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.UpstreamPriorityIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		priority, err := input.Value()
		if err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		if _, found, err := db.GetUpstream(r.Context(), state.DB, id); err != nil {
			apperr.WriteError(w, err)
			return
		} else if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		updated, err := db.SetUpstreamPriority(r.Context(), state.DB, id, priority)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()
		applyRuntimeHealth(state, state.AutoWeightPolicy(), &updated)
		apperr.WriteJSON(w, http.StatusOK, updated)
	}
}

// AdminDeleteUpstream 删除渠道。
func AdminDeleteUpstream(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		deleted, err := db.DeleteUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !deleted {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()
		state.AutoWeight.Reset(id)
		w.WriteHeader(http.StatusNoContent)
	}
}

// AdminTestUpstream 用普通的 GET 请求探测渠道。
func AdminTestUpstream(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		input := models.DefaultTestRequest()
		if err := decodeJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}
		if input.Path == "" {
			input.Path = "/v1/models"
		}

		row, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		targetPath := strings.TrimPrefix(input.Path, "/v1/")
		if targetPath == input.Path {
			targetPath = strings.TrimPrefix(input.Path, "/")
		}
		targetURL := buildProbeURL(row.BaseURL, targetPath, "")

		overrides, err := storedOverrides(&row)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		credential, err := probeKey(r.Context(), state.DB, &row, input.KeyID)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		headers := buildChannelRequestHeaders(nil, credential.apiKey, overrides)

		outcome, err := sendAndLogProbe(r.Context(), state, consoleProbe{
			clientType:   probeChannelTest,
			method:       http.MethodGet,
			url:          targetURL,
			headers:      headers,
			upstreamID:   &row.ID,
			upstreamName: &row.Name,
			keyID:        credential.keyID,
			keyName:      credential.keyName,
		}, probeTimeout(state, row.TimeoutSeconds))
		if err != nil {
			apperr.WriteJSON(w, http.StatusOK, map[string]any{
				"ok": false, "status_code": nil, "message": err.Error(),
			})
			return
		}

		apperr.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":           outcome.status < 400,
			"status_code":  outcome.status,
			"content_type": optionalHeader(outcome.headers, "content-type"),
			"preview":      truncateRunes(outcome.body, 1000),
		})
	}
}

func optionalHeader(headers map[string]string, name string) any {
	if value, present := headers[name]; present {
		return value
	}
	return nil
}

// AdminTestUpstreamModel 通过渠道发送一次推理请求。
func AdminTestUpstreamModel(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.ModelTestRequest
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		row, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		prompt, err := resolveModelTestPrompt(r.Context(), state, &input)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		targetPath, payload, err := modelTestRequest(input.Protocol,
			strings.TrimSpace(input.Model), prompt)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// Claude Code CLI 每次调用 /v1/messages 都会带上这个查询参数。
		targetQuery := ""
		if input.Protocol == "messages" {
			targetQuery = "beta=true"
		}
		targetURL := buildProbeURL(row.BaseURL, targetPath, targetQuery)

		overrides, err := storedOverrides(&row)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		credential, err := probeKey(r.Context(), state.DB, &row, input.KeyID)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		headers := buildProtocolRequestHeaders(input.Protocol, strings.TrimSpace(input.Model),
			credential.apiKey, overrides)
		headersPreview := redactHeaderPreview(headers)

		model := strings.TrimSpace(input.Model)
		outcome, err := sendAndLogProbe(r.Context(), state, consoleProbe{
			clientType:   probeModelTest,
			method:       http.MethodPost,
			url:          targetURL,
			headers:      headers,
			body:         payload,
			upstreamID:   &row.ID,
			upstreamName: &row.Name,
			keyID:        credential.keyID,
			keyName:      credential.keyName,
			model:        &model,
		}, probeTimeout(state, row.TimeoutSeconds))
		if err != nil {
			apperr.WriteJSON(w, http.StatusOK, map[string]any{
				"ok": false, "status_code": nil, "message": err.Error(),
			})
			return
		}

		apperr.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":               outcome.status < 400,
			"status_code":      outcome.status,
			"content_type":     optionalHeader(outcome.headers, "content-type"),
			"response_headers": redactModelTestResponseHeaders(outcome.headers),
			"prompt":           prompt,
			"request": map[string]any{
				"url": targetURL, "headers": headersPreview, "body": json.RawMessage(payload),
			},
			"reply":   extractModelTestReply([]byte(outcome.body)),
			"preview": truncateRunes(outcome.body, 10000),
		})
	}
}

func resolveModelTestPrompt(ctx context.Context, state *appstate.State,
	input *models.ModelTestRequest) (string, error) {
	if prompt := strings.TrimSpace(input.Prompt); prompt != "" {
		return prompt, nil
	}
	templates, err := db.ListModelTestPromptTemplates(ctx, state.DB)
	if err != nil {
		return "", err
	}
	for _, template := range templates {
		if template.ID == input.PromptTemplateID {
			return template.Prompt, nil
		}
	}
	return "", apperr.NotFound("model test prompt template not found")
}

// modelTestRequest 按模板类型构造路径和载荷。
func modelTestRequest(requestKind, model, prompt string) (string, json.RawMessage, error) {
	var path string
	var payload any
	switch requestKind {
	case "responses":
		path = "responses"
		payload = map[string]any{
			"model": model, "input": prompt, "max_output_tokens": 1000,
		}
	case "chat_completions":
		path = "chat/completions"
		payload = map[string]any{
			"model":      model,
			"messages":   []map[string]string{{"role": "user", "content": prompt}},
			"max_tokens": 1000,
		}
	case "messages":
		// [1m] 后缀是 CLI 给 1M 上下文窗口起的别名，由客户端解析成 context-1m
		// 的 beta 头。提供商只列出不带后缀的 id，所以后缀不能进入 model 字段。
		path = "messages"
		payload = map[string]any{
			"model":      stripContext1MSuffix(model),
			"max_tokens": 1000,
			"messages":   []map[string]string{{"role": "user", "content": prompt}},
		}
	default:
		return "", nil, apperr.BadRequest("unsupported template request kind")
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", nil, apperr.JSON(err)
	}
	return path, encoded, nil
}

func redactModelTestResponseHeaders(headers map[string]string) map[string]string {
	redacted := make(map[string]string, len(headers))
	for name, value := range headers {
		switch name {
		case "set-cookie", "authorization", "x-api-key":
			redacted[name] = "[redacted]"
		default:
			redacted[name] = value
		}
	}
	return redacted
}

// extractModelTestReply 从提供商的响应里取出助手的文本。
func extractModelTestReply(body []byte) any {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}

	// OpenAI Chat Completions.
	if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if message, ok := choice["message"].(map[string]any); ok {
				if content, ok := message["content"].(string); ok {
					return content
				}
			}
		}
	}

	// Anthropic Messages.
	if content, ok := payload["content"].([]any); ok {
		var parts []string
		for _, item := range content {
			block, ok := item.(map[string]any)
			if !ok || block["type"] != "text" {
				continue
			}
			if text, ok := block["text"].(string); ok {
				parts = append(parts, text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}

	// OpenAI Responses.
	if output, ok := payload["output"].([]any); ok {
		var parts []string
		for _, item := range output {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			content, ok := entry["content"].([]any)
			if !ok {
				continue
			}
			for _, block := range content {
				fields, ok := block.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := fields["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}

	return nil
}

// fetchModelsForTarget 列出一个 base URL 公布的模型。extraHeaders 由调用方检查过。
func fetchModelsForTarget(ctx context.Context, state *appstate.State, upstreamID *int64,
	upstreamName *string, baseURL string, credential probeCredential, extraHeaders map[string]string,
	timeoutSeconds float64) (models.ModelListOut, error) {
	targetURL := buildProbeURL(baseURL, "models", "")
	headers := buildChannelRequestHeaders(nil, credential.apiKey, extraHeaders)

	outcome, err := sendAndLogProbe(ctx, state, consoleProbe{
		clientType:   probeModelList,
		method:       http.MethodGet,
		url:          targetURL,
		headers:      headers,
		upstreamID:   upstreamID,
		upstreamName: upstreamName,
		keyID:        credential.keyID,
		keyName:      credential.keyName,
	}, probeTimeout(state, timeoutSeconds))
	if err != nil {
		return models.ModelListOut{}, apperr.Upstream("upstream request failed: " + err.Error())
	}

	if outcome.status < 200 || outcome.status >= 300 {
		return models.ModelListOut{}, apperr.Upstream(fmt.Sprintf(
			"upstream returned HTTP %d: %s", outcome.status, truncateRunes(outcome.body, 300)))
	}

	if !json.Valid([]byte(outcome.body)) {
		return models.ModelListOut{}, apperr.Upstream("upstream did not return JSON")
	}
	ids := extractModelIDs(json.RawMessage(outcome.body))
	if len(ids) == 0 {
		return models.ModelListOut{}, apperr.Upstream(
			"upstream response did not contain model ids")
	}
	return models.ModelListOut{Models: ids}, nil
}

// AdminFetchUpstreamModels 列出已保存渠道公布的模型。
func AdminFetchUpstreamModels(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		row, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}
		extra, err := storedOverrides(&row)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		credential, err := probeKey(r.Context(), state.DB, &row, 0)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		list, err := fetchModelsForTarget(r.Context(), state, &row.ID, &row.Name,
			row.BaseURL, credential, extra, row.TimeoutSeconds)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, list)
	}
}

// AdminFetchModelsPreview 列出管理员手工填写的 base URL 有哪些模型。
func AdminFetchModelsPreview(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input models.ModelFetchIn
		if err := decodeJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 预览会直接连接表单里填的地址，所以这里也要校验 URL，不能只靠保存渠道
		// 时的校验。
		baseURL, err := models.ValidateBaseURL(input.BaseURL)
		if err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		extra := input.ExtraHeaders
		if extra == nil {
			extra = map[string]string{}
		}
		if err := validateOverrides(extra); err != nil {
			apperr.WriteError(w, err)
			return
		}

		timeout := state.EffectiveUpstreamTimeoutSeconds()
		if input.TimeoutSeconds != nil {
			// 上限和已保存的渠道相同：值太大会让 Duration 溢出，探测立刻就超时。
			if seconds := *input.TimeoutSeconds; seconds < 0 || seconds > models.UpstreamMaxTimeoutSeconds {
				apperr.WriteError(w, apperr.BadRequest("timeout_seconds must be between 0 and 3600"))
				return
			}
			timeout = *input.TimeoutSeconds
		}

		// 已保存渠道的表单里，Key 空白表示用存着的某一把，因为表单只拿得到它的名称。
		apiKey := input.APIKey
		if (apiKey == nil || strings.TrimSpace(*apiKey) == "") && input.UpstreamID != 0 {
			row, found, err := db.GetUpstream(r.Context(), state.DB, input.UpstreamID)
			if err != nil {
				apperr.WriteError(w, err)
				return
			}
			if !found {
				apperr.WriteError(w, apperr.NotFound("upstream not found"))
				return
			}
			credential, err := probeKey(r.Context(), state.DB, &row, input.KeyID)
			if err != nil {
				apperr.WriteError(w, err)
				return
			}
			apiKey = credential.apiKey
		}

		// 预览用的是表单里填的 base URL，可能和存着的渠道不同，所以日志行不归到
		// 任何渠道，也不写 Key。
		list, err := fetchModelsForTarget(r.Context(), state, nil, nil,
			baseURL, probeCredential{apiKey: apiKey}, extra, timeout)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, list)
	}
}

// balanceProbeLimit 限制查余额时同时读取一个渠道的几把 Key。
const balanceProbeLimit = 4

// balanceReader 读取一把 Key 的余额，整理成控制台显示用的结构：先是 "ok"，再是
// 各项金额或 "message"。传入的 probe 已带好凭证和归属，URL 由 balanceReader
// 自己选。
type balanceReader func(ctx context.Context, state *appstate.State, baseURL string,
	probe consoleProbe, timeout time.Duration) map[string]any

// serveBalances 对渠道每把启用的 Key 各查一次余额，结果按 Key 的顺序排列。某一
// 把失败不影响其他 Key 的结果，例如：
//
//	{"keys": [{"key_id": 3, "key_name": "a", "ok": true, "remaining_usd": 4.2},
//	          {"key_id": 5, "key_name": "", "ok": false, "message": "渠道返回 HTTP 401"}]}
//
// 没有 Key 的渠道只有一条结果，key_id 为 0。
func serveBalances(state *appstate.State, read balanceReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		row, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		extra, err := storedOverrides(&row)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		credentials, err := balanceCredentials(r.Context(), state.DB, &row)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 并行查询，每次只查几把。一把接一把地查，Key 都很慢的渠道会让对话框等
		// 上所有超时加起来那么久。
		timeout := probeTimeout(state, row.TimeoutSeconds)
		results := make([]map[string]any, len(credentials))
		slots := make(chan struct{}, balanceProbeLimit)
		var group sync.WaitGroup
		for i, credential := range credentials {
			group.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()

				result := read(r.Context(), state, row.BaseURL, consoleProbe{
					clientType:   probeBalance,
					method:       http.MethodGet,
					headers:      buildChannelRequestHeaders(nil, credential.apiKey, extra),
					upstreamID:   &row.ID,
					upstreamName: &row.Name,
					keyID:        credential.keyID,
					keyName:      credential.keyName,
				}, timeout)
				result["key_id"] = credential.keyID
				result["key_name"] = credential.keyName
				results[i] = result
			})
		}
		group.Wait()

		apperr.WriteJSON(w, http.StatusOK, map[string]any{"keys": results})
	}
}

// AdminFetchUpstreamBalance 读取 new-api 风格的账单接口。
func AdminFetchUpstreamBalance(state *appstate.State) http.HandlerFunc {
	return serveBalances(state, readNewAPIBalance)
}

// readNewAPIBalance 读取一把 Key 的 new-api 账单：上限看 subscription，已花的看
// usage。
func readNewAPIBalance(ctx context.Context, state *appstate.State, baseURL string,
	probe consoleProbe, timeout time.Duration) map[string]any {
	probe.url = buildProbeURL(baseURL, "dashboard/billing/subscription", "")
	subscription, err := sendAndLogProbe(ctx, state, probe, timeout)
	if err != nil {
		return map[string]any{"ok": false, "message": "请求失败: " + err.Error()}
	}
	if subscription.status != http.StatusOK {
		return map[string]any{
			"ok":      false,
			"message": fmt.Sprintf("渠道返回 HTTP %d", subscription.status),
		}
	}

	var subscriptionPayload map[string]any
	if err := json.Unmarshal([]byte(subscription.body), &subscriptionPayload); err != nil {
		return map[string]any{"ok": false, "message": "渠道未返回 JSON"}
	}

	// 用量接口查不到不算失败：渠道只报告剩余余额，也照样有用。
	var usedUSD *float64
	probe.url = buildProbeURL(baseURL, "dashboard/billing/usage", billingUsageRange())
	usage, err := sendAndLogProbe(ctx, state, probe, timeout)
	if err == nil && usage.status == http.StatusOK {
		var usagePayload map[string]any
		if json.Unmarshal([]byte(usage.body), &usagePayload) == nil {
			if total, ok := usagePayload["total_usage"].(float64); ok {
				// new-api 报告的用量以美分为单位。
				converted := total / 100.0
				usedUSD = &converted
			}
		}
	}

	var totalUSD *float64
	for _, key := range []string{"hard_limit_usd", "system_hard_limit_usd", "soft_limit_usd"} {
		if value, ok := subscriptionPayload[key].(float64); ok {
			totalUSD = &value
			break
		}
	}

	var remainingUSD *float64
	if totalUSD != nil && usedUSD != nil {
		remaining := *totalUSD - *usedUSD
		remainingUSD = &remaining
	} else {
		for _, key := range []string{"total_available", "remain_quota", "remaining", "balance"} {
			if value, ok := subscriptionPayload[key].(float64); ok {
				remainingUSD = &value
				break
			}
		}
	}

	if totalUSD == nil && remainingUSD == nil {
		return map[string]any{"ok": false, "message": "无法从响应中识别余额字段"}
	}
	return map[string]any{
		"ok":            true,
		"provider":      "new-api",
		"total_usd":     totalUSD,
		"used_usd":      usedUSD,
		"remaining_usd": remainingUSD,
	}
}

// AdminFetchUpstreamSub2APIBalance 读取 sub2api 风格的用量接口。
func AdminFetchUpstreamSub2APIBalance(state *appstate.State) http.HandlerFunc {
	return serveBalances(state, readSub2APIBalance)
}

// readSub2APIBalance 读取一把 Key 的 sub2api 用量，余额就在其中。
func readSub2APIBalance(ctx context.Context, state *appstate.State, baseURL string,
	probe consoleProbe, timeout time.Duration) map[string]any {
	probe.url = buildProbeURL(baseURL, "usage", "")
	outcome, err := sendAndLogProbe(ctx, state, probe, timeout)
	if err != nil {
		return map[string]any{
			"ok": false, "provider": "sub2api", "message": "请求失败: " + err.Error(),
		}
	}

	if outcome.status < 200 || outcome.status >= 300 {
		message := fmt.Sprintf("渠道返回 HTTP %d", outcome.status)
		if preview := truncateRunes(outcome.body, 160); preview != "" {
			message += ": " + preview
		}
		return map[string]any{"ok": false, "provider": "sub2api", "message": message}
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(outcome.body), &payload); err != nil {
		return map[string]any{"ok": false, "provider": "sub2api", "message": "渠道未返回 JSON"}
	}

	parsed, ok := parseSub2APIBalancePayload(payload)
	if !ok {
		return map[string]any{
			"ok": false, "provider": "sub2api",
			"message": "无法从 sub2api 响应中识别余额字段",
		}
	}
	return parsed
}

// jsonNumberAt 返回第一条能取到数字的路径上的值，数字写成字符串也接受，因为各家
// 提供商的编码不一致。
func jsonNumberAt(payload map[string]any, pointers [][]string) *float64 {
	for _, pointer := range pointers {
		value := valueAtPath(payload, pointer)
		switch typed := value.(type) {
		case float64:
			return &typed
		case string:
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64); err == nil {
				return &parsed
			}
		}
	}
	return nil
}

func jsonStringAt(payload map[string]any, pointers [][]string) *string {
	for _, pointer := range pointers {
		if text, ok := valueAtPath(payload, pointer).(string); ok {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				return &trimmed
			}
		}
	}
	return nil
}

func valueAtPath(payload map[string]any, path []string) any {
	var current any = payload
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = object[key]
	}
	return current
}

func parseSub2APIBalancePayload(payload map[string]any) (map[string]any, bool) {
	remainingUSD := jsonNumberAt(payload, [][]string{
		{"remaining"}, {"balance"}, {"quota", "remaining"}, {"quota", "balance"},
	})
	usedUSD := jsonNumberAt(payload, [][]string{
		{"usage", "total", "actual_cost"}, {"usage", "total", "cost"},
		{"total_actual_cost"}, {"total_cost"}, {"used"}, {"usage"},
	})
	totalUSD := jsonNumberAt(payload, [][]string{
		{"total"}, {"quota", "total"}, {"limit"},
	})

	if remainingUSD == nil && usedUSD == nil && totalUSD == nil {
		return nil, false
	}

	unit := "USD"
	if parsed := jsonStringAt(payload, [][]string{{"unit"}, {"quota", "unit"}}); parsed != nil {
		unit = *parsed
	}

	var isValid any
	for _, key := range []string{"isValid", "is_active"} {
		if value, ok := payload[key].(bool); ok {
			isValid = value
			break
		}
	}

	return map[string]any{
		"ok":            true,
		"provider":      "sub2api",
		"total_usd":     totalUSD,
		"used_usd":      usedUSD,
		"remaining_usd": remainingUSD,
		"unit":          unit,
		"plan_name": jsonStringAt(payload, [][]string{
			{"planName"}, {"plan_name"}, {"plan"},
		}),
		"is_valid": isValid,
		"mode":     jsonStringAt(payload, [][]string{{"mode"}}),
	}, true
}

// AdminExportUpstreams 把渠道导出为 JSON 文档。
func AdminExportUpstreams(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req models.ExportUpstreamsRequest
		if err := decodeJSON(w, r, &req); err != nil {
			apperr.WriteError(w, err)
			return
		}

		ctx := r.Context()
		rows, err := db.ListUpstreams(ctx, state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 指定了 ID 就按 ID 过滤
		filtered := rows
		if len(req.IDs) > 0 {
			idSet := make(map[int64]bool)
			for _, id := range req.IDs {
				idSet[id] = true
			}
			filtered = []models.UpstreamOut{}
			for _, row := range rows {
				if idSet[row.ID] {
					filtered = append(filtered, row)
				}
			}
		}

		groups, err := db.ListGroups(ctx, state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		groupNames := make(map[int64]string, len(groups))
		for _, group := range groups {
			groupNames[group.ID] = group.Name
		}

		// 构造导出项
		channels := make([]models.ChannelExportItem, 0, len(filtered))
		for _, out := range filtered {
			timeout := out.TimeoutSeconds
			archived := out.Archived
			names := make([]string, 0, len(out.GroupIDs))
			for _, id := range out.GroupIDs {
				if name, ok := groupNames[id]; ok {
					names = append(names, name)
				}
			}
			item := models.ChannelExportItem{
				Name:              out.Name,
				BaseURL:           out.BaseURL,
				ModelNames:        out.ModelNames,
				ModelPrefixes:     out.ModelPrefixes,
				ModelMappings:     out.ModelMappings,
				EffortMappings:    out.EffortMappings,
				Priority:          out.Priority,
				Weight:            out.Weight,
				AutoWeightEnabled: out.AutoWeightEnabled,
				Enabled:           out.Enabled,
				ExtraHeaders:      out.ExtraHeaders,
				TimeoutSeconds:    &timeout,
				RateLimit:         out.RateLimit,
				GroupIDs:          out.GroupIDs,
				GroupNames:        names,
				Archived:          &archived,

				EnabledBeforeArchive: out.EnabledBeforeArchive,
			}
			// 要求带 API Key 且渠道有 Key 时才写入
			if req.IncludeAPIKeys {
				keys, err := db.ListUpstreamKeyValues(ctx, state.DB, out.ID)
				if err != nil {
					apperr.WriteError(w, err)
					return
				}
				for _, key := range keys {
					item.Keys = append(item.Keys, models.ChannelExportKey{
						Name: key.Name, APIKey: key.APIKey, Enabled: key.Enabled,
					})
				}
			} else {
				// Key 挪到请求头里，仍然是 Key。
				item.ExtraHeaders = withoutSensitiveHeaders(out.ExtraHeaders)
			}
			channels = append(channels, item)
		}

		resp := models.ExportUpstreamsResponse{
			Kind:       "wildtoken.channels",
			Version:    1,
			ExportedAt: time.Now().UTC().Format(time.RFC3339),
			Channels:   channels,
		}
		apperr.WriteJSON(w, http.StatusOK, resp)
	}
}

// withoutSensitiveHeaders 去掉带有凭证的请求头覆盖。
func withoutSensitiveHeaders(headers map[string]string) map[string]string {
	kept := make(map[string]string, len(headers))
	for name, value := range headers {
		if !proxy.IsSensitiveHeaderName(name) {
			kept[name] = value
		}
	}
	return kept
}

// validateGroupNames 按新建分组时的规则检查每个名称。
func validateGroupNames(names []string) error {
	for _, name := range names {
		group := models.GroupIn{Name: name}
		if err := group.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// keepSensitiveHeaders 在导入的请求头里补上渠道已存的凭证类请求头，只补导入里没
// 写的；写了的以导入为准。
func keepSensitiveHeaders(stored string, imported map[string]string) map[string]string {
	existing := map[string]string{}
	if err := json.Unmarshal([]byte(stored), &existing); err != nil {
		return imported
	}

	merged := make(map[string]string, len(imported)+len(existing))
	named := make(map[string]bool, len(imported))
	for name, value := range imported {
		merged[name] = value
		named[strings.ToLower(name)] = true
	}
	for name, value := range existing {
		if proxy.IsSensitiveHeaderName(name) && !named[strings.ToLower(name)] {
			merged[name] = value
		}
	}
	return merged
}

// importedKeys 把文档里的 keys 转成 Key 列表，一把都没有时返回 nil：这时旧的
// api_key 字段若有值，它就是唯一的 Key；覆盖导入则保留渠道原有的 Key。
func importedKeys(keys []models.ChannelExportKey) *[]models.UpstreamKeyIn {
	if len(keys) == 0 {
		return nil
	}
	listed := make([]models.UpstreamKeyIn, 0, len(keys))
	for _, key := range keys {
		enabled := key.Enabled
		listed = append(listed, models.UpstreamKeyIn{Name: key.Name, APIKey: key.APIKey, Enabled: &enabled})
	}
	return &listed
}

// AdminImportUpstreams 从 JSON 文档导入渠道。
func AdminImportUpstreams(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req models.ImportUpstreamsRequest
		if err := decodeJSON(w, r, &req); err != nil {
			apperr.WriteError(w, err)
			return
		}

		if req.Mode != "skip" && req.Mode != "overwrite" {
			apperr.WriteError(w, apperr.BadRequest("mode must be 'skip' or 'overwrite'"))
			return
		}

		ctx := r.Context()
		result := models.ImportUpstreamsResponse{
			Items: make([]models.ImportResultItem, 0, len(req.Channels)),
		}

		for _, item := range req.Channels {
			// 转换为 UpstreamIn
			input := models.UpstreamIn{
				Name:              item.Name,
				BaseURL:           item.BaseURL,
				Keys:              importedKeys(item.Keys),
				APIKey:            item.APIKey,
				ModelNames:        item.ModelNames,
				ModelPrefixes:     item.ModelPrefixes,
				ModelMappings:     item.ModelMappings,
				EffortMappings:    item.EffortMappings,
				Priority:          item.Priority,
				Weight:            item.Weight,
				AutoWeightEnabled: item.AutoWeightEnabled,
				Enabled:           item.Enabled,
				ExtraHeaders:      item.ExtraHeaders,
				TimeoutSeconds:    item.TimeoutSeconds,
				RateLimit:         item.RateLimit,
				GroupIDs:          item.GroupIDs,
				Archived:          item.Archived,
			}
			// 归档和写入在同一个事务里，渠道会记下这个值，取消归档时恢复的就是它。
			if item.Archived != nil && *item.Archived && item.EnabledBeforeArchive != nil {
				input.Enabled = *item.EnabledBeforeArchive
			}
			// 文档里仍可能把集合写成 null；原样存下来，控制台就显示不了这个渠道。
			input.Normalize()

			// 校验
			if err := input.Validate(); err != nil {
				msg := err.Error()
				result.Items = append(result.Items, models.ImportResultItem{
					Name:    item.Name,
					Action:  "failed",
					Message: &msg,
				})
				result.Failed++
				continue
			}

			if err := validateOverrides(input.ExtraHeaders); err != nil {
				msg := err.Error()
				result.Items = append(result.Items, models.ImportResultItem{
					Name:    item.Name,
					Action:  "failed",
					Message: &msg,
				})
				result.Failed++
				continue
			}

			// 和渠道一起检查，赶在为它新建缺失的分组之前。
			if err := validateGroupNames(item.GroupNames); err != nil {
				msg := err.Error()
				result.Items = append(result.Items, models.ImportResultItem{
					Name:    item.Name,
					Action:  "failed",
					Message: &msg,
				})
				result.Failed++
				continue
			}

			// 检查是否已存在。用的是 Validate 去掉首尾空白后留在 input 里的名称，
			// 存库的也是它：以前 " foo " 查不到已有的 "foo"，插入时又和它冲突。
			existing, found, err := db.GetUpstreamByName(ctx, state.DB, input.Name)
			if err != nil {
				msg := "database error: " + err.Error()
				result.Items = append(result.Items, models.ImportResultItem{
					Name:    item.Name,
					Action:  "failed",
					Message: &msg,
				})
				result.Failed++
				continue
			}

			if found && req.Mode == "skip" {
				result.Items = append(result.Items, models.ImportResultItem{
					Name:   item.Name,
					Action: "skipped",
				})
				result.Skipped++
				continue
			}

			// 名称优先于 id：id 是导出文档那一方的分组编号。这里缺失的分组会
			// 新建，免得渠道落进碰巧占用同一个 id 的别的分组。
			if len(item.GroupNames) > 0 {
				ids, err := db.EnsureGroups(ctx, state.DB, item.GroupNames)
				if err != nil {
					msg := "group lookup failed: " + err.Error()
					result.Items = append(result.Items, models.ImportResultItem{
						Name:    item.Name,
						Action:  "failed",
						Message: &msg,
					})
					result.Failed++
					continue
				}
				input.GroupIDs = ids
			}

			if found {
				// 文档没写分组就保留渠道原来的，和没写 archived 就保留归档状态
				// 一样。以前当成空的选择，渠道会移到默认分组，而且只剩这一个。
				if item.GroupIDs == nil && len(item.GroupNames) == 0 {
					ids, err := db.ListUpstreamGroupIDs(ctx, state.DB, existing.ID)
					if err != nil {
						msg := "group lookup failed: " + err.Error()
						result.Items = append(result.Items, models.ImportResultItem{
							Name:    item.Name,
							Action:  "failed",
							Message: &msg,
						})
						result.Failed++
						continue
					}
					input.GroupIDs = ids
				}

				// 覆盖。文档没写的凭证类请求头保留下来，和 API Key 一样：不带
				// Key 的导出会把两者都略去。
				input.ExtraHeaders = keepSensitiveHeaders(existing.ExtraHeaders, input.ExtraHeaders)
				update := models.UpstreamUpdate{
					UpstreamIn:  input,
					ClearAPIKey: false, // 导入里没有 Key 时保留原有的
				}
				_, err := db.UpdateUpstream(ctx, state.DB, existing.ID, &update)
				if err != nil {
					msg := "update failed: " + err.Error()
					result.Items = append(result.Items, models.ImportResultItem{
						Name:    item.Name,
						Action:  "failed",
						Message: &msg,
					})
					result.Failed++
					continue
				}

				state.AutoWeight.Reset(existing.ID)
				result.Items = append(result.Items, models.ImportResultItem{
					Name:   item.Name,
					Action: "updated",
				})
				result.Updated++
			} else {
				// 新建
				_, err := db.CreateUpstream(ctx, state.DB, &input)
				if err != nil {
					msg := "create failed: " + err.Error()
					result.Items = append(result.Items, models.ImportResultItem{
						Name:    item.Name,
						Action:  "failed",
						Message: &msg,
					})
					result.Failed++
					continue
				}

				result.Items = append(result.Items, models.ImportResultItem{
					Name:   item.Name,
					Action: "created",
				})
				result.Created++
			}
		}

		// 全部改完后让缓存失效
		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()

		apperr.WriteJSON(w, http.StatusOK, result)
	}
}
