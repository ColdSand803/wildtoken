package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/imagestore"
	"github.com/liguangsheng/wildtoken/internal/logbody"
	"github.com/liguangsheng/wildtoken/internal/metrics"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// attemptTimeout bounds one upstream attempt and reports whether it was the
// thing that ended it.
//
// The bound is on silence, not on total duration. A deadline over the whole
// attempt cut off streaming answers for the offence of being long, which is
// exactly what a reasoning model produces; each chunk that arrives restarts the
// clock, so what remains bounded is "the upstream stopped sending".
//
// Knowing whether the clock ran out is what separates a gateway timeout from a
// client that walked away, since both reach the read as a cancelled context.
type attemptTimeout struct {
	cancel  context.CancelFunc
	timer   *time.Timer
	window  time.Duration
	expired atomic.Bool
	// streaming is set once a stream is being relayed. From then on a client
	// that leaves gets drainGrace of the upstream read for its usage rather
	// than an immediate cancel.
	streaming atomic.Bool
	unfollow  func() bool
}

// drainGrace bounds how long an abandoned stream is still read for its usage.
// The usage follows the last content within milliseconds; what the grace cuts
// off is a long answer nobody is waiting for.
const drainGrace = 2 * time.Second

// newAttemptTimeout starts an attempt whose context follows the client's by
// hand. Derived from it directly, a client leaving cancelled the upstream read
// before the usage arriving after the content could be seen, and a stream
// abandoned there was never billed.
func newAttemptTimeout(clientCtx context.Context, window time.Duration) (context.Context, *attemptTimeout) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(clientCtx))
	timeout := &attemptTimeout{cancel: cancel, window: window}
	timeout.timer = time.AfterFunc(window, func() {
		// Recorded before cancelling, so a reader woken by the cancellation
		// always sees the reason for it.
		timeout.expired.Store(true)
		cancel()
	})
	timeout.unfollow = context.AfterFunc(clientCtx, func() {
		if timeout.streaming.Load() {
			time.AfterFunc(drainGrace, cancel)
			return
		}
		cancel()
	})
	return ctx, timeout
}

// extend restarts the clock: the attempt is waiting on the upstream again.
func (t *attemptTimeout) extend() { t.timer.Reset(t.window) }

// pause stops the clock while the caller is busy downstream. A slow client is
// not the upstream going quiet; counted as such, it got the channel a 504 and
// a health penalty.
func (t *attemptTimeout) pause() { t.timer.Stop() }

// Expired reports whether this timeout ended the attempt.
func (t *attemptTimeout) Expired() bool { return t.expired.Load() }

// stop releases the timer and the attempt's context.
func (t *attemptTimeout) stop() {
	t.unfollow()
	t.timer.Stop()
	t.cancel()
}

// IsChannelFault reports whether a failed status is the channel's own doing,
// to be charged to its health at once.
//
// A 5xx, 408 or 429 is: the channel is down, slow or saturated. Any other 4xx
// may be the request's fault instead — a prompt too long for any model — and
// charging those let a few bad requests take every channel out of routing. The
// caller charges them only once another channel has served the same request.
func IsChannelFault(status int) bool {
	return status < 400 || status >= 500 ||
		status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
}

// BuildUpstreamURL builds the full upstream URL for a proxied path.
func BuildUpstreamURL(upstream *models.UpstreamRow, path, queryParams string) string {
	base := strings.TrimRight(upstream.BaseURL, "/")
	suffix := strings.TrimLeft(path, "/")

	// A base that already ends in /v1 is not given a second one.
	target := base + "/v1/" + suffix
	if strings.HasSuffix(base, "/v1") {
		target = base + "/" + suffix
	}
	if queryParams != "" {
		target += "?" + queryParams
	}
	return target
}

// ExtractReasoningEffort reads the requested effort from an OpenAI- or
// Anthropic-compatible request body.
//
// It supports the top-level reasoning_effort (chat completions and the o-series),
// the nested reasoning.effort (Responses API style), and the nested
// output_config.effort (Anthropic Messages API style).
func ExtractReasoningEffort(body []byte) *string {
	members, _, numbersFit, ok := scanObject(body)
	if !ok || !numbersFit {
		return nil
	}
	return reasoningEffort(body, members)
}

func mappedReasoningEffort(requestEffort *string, mappings map[string]string,
	preparedBody replayBody) *string {
	if requestEffort == nil {
		return nil
	}
	mapped, ok := mappings[strings.ToLower(*requestEffort)]
	if !ok {
		mapped, ok = mappings["*"]
	}
	if !ok || mapped == *requestEffort {
		return requestEffort
	}
	mapped = strings.TrimSpace(mapped)
	if mapped == "" {
		return ExtractReasoningEffort(preparedBody.bytes())
	}
	return &mapped
}

// EffortMappingsFromRow decodes a channel's stored reasoning-effort rewrites.
//
// The empty and "{}" cases are answered without parsing, because this runs on
// every proxied request and almost no channel configures a rewrite.
func EffortMappingsFromRow(stored string) map[string]string {
	trimmed := strings.TrimSpace(stored)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	var mappings map[string]string
	if err := json.Unmarshal([]byte(trimmed), &mappings); err != nil {
		return nil
	}
	return mappings
}

// effortEdits applies exact mappings in all three effort locations and detects
// whether the caller supplied any effort, including across duplicate fields.
func effortEdits(body []byte, members []member, mappings map[string]string) ([]jsonEdit, bool) {
	if len(mappings) == 0 {
		return nil, false
	}

	var edits []jsonEdit
	specified := false
	rewrite := func(start, end int) {
		raw := body[start:end]
		value, ok := formatEffortJSON(raw)
		if !ok {
			// Null and blank strings are unset. Forward other invalid values as sent.
			specified = specified || (raw[0] != '"' && string(raw) != "null")
			return
		}
		specified = true
		replacement, mapped := mappings[strings.ToLower(value)]
		if !mapped {
			replacement, mapped = mappings["*"]
		}
		if mapped && replacement != value {
			encoded, _ := json.Marshal(replacement)
			edits = append(edits, jsonEdit{start: start, end: end, text: encoded})
		}
	}
	for _, m := range members {
		switch m.name {
		case "reasoning_effort":
			rewrite(m.start, m.end)
		case "reasoning", "output_config":
			nested, _, _ := objectMembers(body[m.start:m.end])
			for _, n := range nested {
				if n.name == "effort" {
					rewrite(m.start+n.start, m.start+n.end)
				}
			}
		}
	}
	return edits, specified
}

func defaultEffortEdits(body []byte, members []member, closing int, path, effort string) []jsonEdit {
	encoded, _ := json.Marshal(effort)
	var parent string
	switch models.ProxyPath(path) {
	case "chat/completions":
		return setEffortMember(nil, 0, members, closing, "reasoning_effort", encoded)
	case "responses":
		parent = "reasoning"
	case "messages":
		parent = "output_config"
	default:
		return nil
	}

	object := `{"effort":` + string(encoded) + `}`
	var edits []jsonEdit
	for _, m := range members {
		if m.name != parent {
			continue
		}
		value := body[m.start:m.end]
		if string(value) == "null" {
			edits = append(edits, jsonEdit{start: m.start, end: m.end, text: []byte(object)})
			continue
		}
		nested, nestedClosing, ok := objectMembers(value)
		if !ok {
			return nil
		}
		edits = setEffortMember(edits, m.start, nested, nestedClosing, "effort", encoded)
	}
	if len(edits) == 0 {
		edits = append(edits, insertMember(0, members, closing, `"`+parent+`":`+object))
	}
	return edits
}

func setEffortMember(edits []jsonEdit, base int, members []member, closing int, name string, value []byte) []jsonEdit {
	before := len(edits)
	for _, m := range members {
		if m.name == name {
			edits = append(edits, jsonEdit{start: base + m.start, end: base + m.end, text: value})
		}
	}
	if len(edits) == before {
		edits = append(edits, insertMember(base, members, closing, `"`+name+`":`+string(value)))
	}
	return edits
}

// modelEdits points every "model" at the forwarded name. Every one, not only
// the last that routing read: an upstream reading the first of two duplicates
// must not get a model the gateway never checked.
func modelEdits(body []byte, members []member, forwardModel string) []jsonEdit {
	encoded, err := json.Marshal(forwardModel)
	if err != nil {
		return nil
	}

	var edits []jsonEdit
	for _, m := range members {
		if m.name != "model" {
			continue
		}
		var current string
		if json.Unmarshal(body[m.start:m.end], &current) != nil || current == forwardModel {
			continue
		}
		edits = append(edits, jsonEdit{start: m.start, end: m.end, text: encoded})
	}
	return edits
}

// usageEdits sets stream_options.include_usage on a streaming chat completion:
// many OpenAI-compatible upstreams leave usage out of the stream unless asked,
// and the gateway records it.
func usageEdits(body []byte, members []member, closing int) []jsonEdit {
	const options = `{"include_usage":true}`

	var edits []jsonEdit
	found := false
	for _, m := range members {
		if m.name != "stream_options" {
			continue
		}
		found = true

		value := body[m.start:m.end]
		nested, nestedClosing, ok := objectMembers(value)
		if !ok {
			// A non-object, null included, is replaced rather than merged.
			edits = append(edits, jsonEdit{start: m.start, end: m.end, text: []byte(options)})
			continue
		}

		asked := false
		for _, n := range nested {
			if n.name != "include_usage" {
				continue
			}
			asked = true
			if string(value[n.start:n.end]) != "true" {
				edits = append(edits, jsonEdit{start: m.start + n.start, end: m.start + n.end,
					text: []byte("true")})
			}
		}
		if !asked {
			edits = append(edits, insertMember(m.start, nested, nestedClosing, `"include_usage":true`))
		}
	}
	if !found {
		edits = append(edits, insertMember(0, members, closing, `"stream_options":`+options))
	}
	return edits
}

// PrepareUpstreamBody rewrites a JSON request body for its selected upstream:
// the forwarded model, the channel's effort mapping, and the usage option a
// streaming chat completion needs. Every other byte reaches the upstream as
// the caller sent it.
//
// effortMappings rewrites explicit efforts and can supply a default when absent.
func PrepareUpstreamBody(body []byte, forwardModel *string, path string,
	effortMappings map[string]string) []byte {
	members, closing, ok := objectMembers(body)
	if !ok {
		return body
	}
	edits, _ := requestEdits(body, members, closing, forwardModel, path, effortMappings)
	return applyEdits(body, edits)
}

func requestEdits(body []byte, members []member, closing int,
	forwardModel *string, path string, effortMappings map[string]string) ([]jsonEdit, *string) {
	edits, specified := effortEdits(body, members, effortMappings)
	var addedEffort *string
	if !specified {
		value := strings.TrimSpace(effortMappings["default"])
		if value == "" {
			value = strings.TrimSpace(effortMappings["*"])
		}
		if value != "" {
			edits = defaultEffortEdits(body, members, closing, path, value)
			if len(edits) != 0 {
				addedEffort = &value
			}
		}
	}
	if forwardModel != nil {
		edits = append(edits, modelEdits(body, members, *forwardModel)...)
	}
	if strings.Trim(path, "/") == "chat/completions" && requestsStreaming(body, members) {
		edits = append(edits, usageEdits(body, members, closing)...)
	}
	return edits, addedEffort
}

// requestsStreaming reads "stream" as json.Unmarshal would: the last one wins.
func requestsStreaming(body []byte, members []member) bool {
	stream := false
	for _, m := range members {
		if m.name == "stream" {
			stream = string(body[m.start:m.end]) == "true"
		}
	}
	return stream
}

// PreparedRequest is everything derived from one attempt's request: the URL,
// headers, upstream body, and their log snapshots.
//
// It is computed once and shared by the caller's abort-log fallback and the
// real upstream call, instead of each redoing the same JSON parsing and
// truncation work.
type PreparedRequest struct {
	Path           string
	URL            string
	ForwardHeaders map[string]string
	upstreamBody   replayBody
	// ReasoningEffort is what the caller asked for. UpstreamReasoningEffort is
	// what the upstream was sent after any exact or default mapping.
	ReasoningEffort         *string
	UpstreamReasoningEffort *string
	DownstreamSnapshot      *logbody.Snapshot
	UpstreamSnapshot        *logbody.Snapshot
}

// PrepareRequest resolves one attempt against its selected upstream.
func PrepareRequest(downstreamHeaders http.Header, upstream *models.UpstreamRow,
	method, path, queryParams string, forwardModel *string, body []byte,
	logBodyMaxBytes int) (*PreparedRequest, error) {
	target := "/v1/" + strings.TrimLeft(path, "/")
	if queryParams != "" {
		target += "?" + queryParams
	}
	return PrepareRequestWithDownstreamTarget(downstreamHeaders, upstream, method, target,
		path, queryParams, forwardModel, body, logBodyMaxBytes)
}

// PrepareRequestWithDownstreamTarget prepares the upstream request while
// retaining the original downstream request target for its own snapshot.
// DownstreamTarget should be the incoming URL's RequestURI, before gateway-only
// query parameters are removed or the selected upstream base URL is applied.
func PrepareRequestWithDownstreamTarget(downstreamHeaders http.Header, upstream *models.UpstreamRow,
	method, downstreamTarget, path, queryParams string, forwardModel *string, body []byte,
	logBodyMaxBytes int) (*PreparedRequest, error) {
	parsedBody, err := ParseRequestBody(downstreamHeaders, body)
	if err != nil {
		return nil, err
	}
	return PrepareRequestWithParsedBody(downstreamHeaders, upstream, method, downstreamTarget,
		path, queryParams, forwardModel, parsedBody, logBodyMaxBytes)
}

// PrepareRequestWithParsedBody reuses request metadata parsed at the HTTP
// boundary, including raw member offsets used by upstream rewriting.
func PrepareRequestWithParsedBody(downstreamHeaders http.Header, upstream *models.UpstreamRow,
	method, downstreamTarget, path, queryParams string, forwardModel *string, body *RequestBody,
	logBodyMaxBytes int) (*PreparedRequest, error) {
	url := BuildUpstreamURL(upstream, path, queryParams)
	forwardHeaders, err := BuildForwardHeaders(downstreamHeaders, upstream, path)
	if err != nil {
		return nil, err
	}

	effortMappings := EffortMappingsFromRow(upstream.EffortMappings)
	upstreamBody, upstreamEffort, err := body.prepare(forwardModel, path, effortMappings)
	if err != nil {
		return nil, err
	}

	requestCapture, forwardedCapture := upstreamBody.capturePair(body.raw, logBodyMaxBytes)

	return &PreparedRequest{
		Path:                    path,
		URL:                     url,
		ForwardHeaders:          forwardHeaders,
		upstreamBody:            upstreamBody,
		ReasoningEffort:         body.ReasoningEffort(),
		UpstreamReasoningEffort: upstreamEffort,
		DownstreamSnapshot:      requestSnapshot(method, downstreamTarget, flattenHeaders(downstreamHeaders), requestCapture),
		UpstreamSnapshot:        requestSnapshot(method, url, forwardHeaders, forwardedCapture),
	}, nil
}

// Response is a proxied upstream response. Body must always be closed.
type Response struct {
	Status  int
	Headers map[string]string
	Body    io.ReadCloser
}

// Deps are the shared services a proxied request needs.
type Deps struct {
	HTTPClient *http.Client
	AutoWeight *AutoWeightManager
	Metrics    *metrics.Runtime
	LogWriter  *LogWriter
	// Latency collects the rolling measurements least-latency routing ranks by.
	// It may be nil, which every method on it tolerates: a caller that does not
	// route — an admin probe, a test harness — has nothing to contribute.
	Latency *LatencyTracker
	// Images moves generated images out of logged bodies into files. Nil or
	// disabled leaves bodies as they are.
	Images         *imagestore.Store
	DefaultTimeout time.Duration
}

// IsImagePath reports whether a proxied path is an image endpoint
// (images/generations, images/edits, …), whose responses carry base64 images.
func IsImagePath(path string) bool {
	return strings.HasPrefix(strings.TrimPrefix(path, "/v1/"), "images/") ||
		strings.HasPrefix(strings.TrimPrefix(path, "/"), "images/")
}

// RequestContext identifies the caller and the model for one proxied request.
type RequestContext struct {
	DownstreamTokenID   int64
	DownstreamTokenName string
	// ClientIP is the caller's address; empty when it could not be resolved.
	ClientIP string
	// QuotaPeriodStamp is the reset cycle this request was admitted under, carried
	// onto every log entry so its usage settles against that cycle rather than
	// whichever one is current when the row commits.
	QuotaPeriodStamp string
	ClientType       string
	// DeclaredClient is the client named in X-Real-Client; empty when none.
	DeclaredClient  string
	RequestModel    *string
	ForwardModel    *string
	Method          string
	Path            string
	LogBodyMaxBytes int
	// RequestUID is shared by every attempt this downstream request makes, so
	// the rows they each write can be recognised as one request's chain. Empty
	// leaves the column NULL, which is what a caller that does not track
	// attempts should do rather than inventing a value.
	RequestUID string
	// AttemptIndex is 0 for the first upstream attempt.
	AttemptIndex int32
	// ReceivedAt is when the gateway accepted the downstream request, which is
	// the origin PreUpstreamMs is measured from. A zero value leaves that column
	// NULL: an unset origin cannot be distinguished from one at the epoch, and a
	// pre-upstream figure of several decades would be read as real.
	ReceivedAt time.Time
	// FailoverEligible tells this attempt that another one could follow it, which
	// is what licenses the first-event gate to hold a 2xx SSE response back until
	// the stream proves itself.
	//
	// The caller decides, because only the caller knows whether the attempt budget
	// is spent or another channel is routable. With it false the stream is handed
	// over the moment its headers arrive, exactly as before the gate existed:
	// there is no point paying for a decision nobody can act on.
	FailoverEligible bool
	// UpstreamKeyID and UpstreamKeyName name the key this attempt used; 0 and
	// "" for a channel signing in through its headers.
	UpstreamKeyID   int64
	UpstreamKeyName string
	// RequestID is written on this attempt's row, tying it to the other rows
	// of the same downstream request. 0 leaves it unset.
	RequestID int64
	// RememberResponse persists provider state before its ID reaches the caller.
	RememberResponse func(string) error
	// HoldFailure, when set, receives the row of an attempt that got no answer
	// instead of the log writer: the caller writes it once it knows whether
	// another attempt replaces this one. nil writes it at once.
	HoldFailure func(LogEntry)
}

// logFailure writes the row of an attempt that got no answer, or hands it to
// the caller holding it.
func (c RequestContext) logFailure(deps Deps, entry LogEntry) {
	if c.HoldFailure != nil {
		c.HoldFailure(entry)
		return
	}
	deps.LogWriter.Schedule(entry)
}

// Retry releases a failed attempt that another attempt replaces. Its row is
// written now and marked retried, so it is not counted as how the request
// ended.
func (r *Response) Retry() {
	switch stream := r.Body.(type) {
	case *sseStream:
		stream.abandon()
	case *bufferedStream:
		stream.markRetried()
		r.Body.Close()
	default:
		r.Body.Close()
	}
}

// Streaming reports whether the body is an upstream event stream.
func (r *Response) Streaming() bool {
	_, ok := r.Body.(*sseStream)
	return ok
}

// Prime holds a streamed response back until it carries content, so a
// failure before that can go to another channel unseen. onHold runs each time
// something is held back. It reports false when the stream failed before any
// content. Any other response is ready as it is.
func (r *Response) Prime(onHold func()) bool {
	if stream, ok := r.Body.(*sseStream); ok {
		return stream.prime(onHold)
	}
	return true
}

// ProxyRequest forwards a request upstream, streaming SSE bodies as they arrive.
func ProxyRequest(ctx context.Context, deps Deps, policy AutoWeightPolicy,
	upstream *models.UpstreamRow, requestCtx RequestContext,
	prepared *PreparedRequest) (*Response, error) {
	start := time.Now()
	autoWeightEnabled := upstream.AutoWeightEnabled == 1

	timeout := deps.DefaultTimeout
	if upstream.TimeoutSeconds > 0 {
		timeout = time.Duration(upstream.TimeoutSeconds * float64(time.Second))
	}
	attemptCtx, attempt := newAttemptTimeout(ctx, timeout)

	request, replay, err := buildUpstreamRequest(attemptCtx, requestCtx.Method, prepared)
	if err != nil {
		attempt.stop()

		// The channel's own configuration is what fails here — a base URL the
		// request builder will not accept. Charging it is what eventually takes
		// it out of routing; without that it keeps full weight and is chosen
		// again for every request it is going to fail in the same way.
		deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)

		// Logged here because the caller disarms its own fallback entry on any
		// error, trusting that the attempt logged itself. This was the one path
		// that did not, so the request left no trace at all.
		message := err.Error()
		statusCode := int32(502)
		entry := baseLogEntry(requestCtx, upstream, prepared, start)
		entry.StatusCode = &statusCode
		entry.DurationMs = elapsedMs(start)
		entry.Error = &message
		entry.SetFailure(FailureStageRequestBuild, statusCode)
		requestCtx.logFailure(deps, entry)

		return nil, apperr.Upstream("the channel's base URL is invalid")
	}

	response, err := deps.HTTPClient.Do(request)
	if replay != nil {
		replay.body.Store(nil)
	}

	// Do returning is the moment the upstream response headers are available, so
	// this is where that sample point is taken. On the failure path it is left
	// unset: no headers arrived, and a figure here would say they did.
	headersMs := elapsedMs(start)
	if err != nil {
		attempt.stop()

		// A client that walks away cancels this request, and the failure that
		// surfaces here looks like any other. It is not the channel's doing, so
		// it is reported as a client abort and left out of the health score.
		clientGone := !attempt.Expired() && ctx.Err() != nil

		statusCode := int32(502)
		stage := FailureStageConnect
		switch {
		case clientGone:
			statusCode = 499
			stage = FailureStageClientCancelled
		case attempt.Expired():
			// The attempt's own clock ran out: a gateway timeout.
			statusCode = 504
		}
		if !clientGone {
			deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
		}

		message := err.Error()
		entry := baseLogEntry(requestCtx, upstream, prepared, start)
		entry.StatusCode = &statusCode
		entry.DurationMs = elapsedMs(start)
		entry.Error = &message
		entry.SetFailure(stage, statusCode)
		requestCtx.logFailure(deps, entry)

		return nil, attemptFailure(statusCode)
	}

	responseHeaders := flattenHeaders(response.Header)
	contentType := responseHeaders["content-type"]
	declaredStream := IsSSEContentType(contentType)
	status := response.StatusCode

	if status >= 200 && status < 300 && declaredStream {
		entry := baseLogEntry(requestCtx, upstream, prepared, start)
		entry.Stream = true
		entry.UpstreamHeadersMs = headersMs
		statusCode := int32(status)
		entry.StatusCode = &statusCode

		var lead *sseLead
		if requestCtx.FailoverEligible {
			// A 2xx header is the channel accepting the request, not answering it.
			// Returning here on the strength of that header is what let a channel
			// that accepts everything and streams nothing swallow requests: the
			// retry loop saw a 2xx and stopped, and the client waited out the
			// timeout on a stream that was never going to speak.
			//
			// So the response is held until one complete event proves the channel
			// is answering. Nothing has reached the client yet, which is the only
			// window in which switching channels is invisible to them.
			var gateErr error
			lead, gateErr = awaitFirstSSEEvent(response.Body,
				func() int32 { return int32(time.Since(start).Milliseconds()) },
				requestCtx.LogBodyMaxBytes)
			if gateErr != nil {
				response.Body.Close()
				attempt.stop()
				return nil, logFirstEventFailure(ctx, deps, policy, upstream,
					autoWeightEnabled, attempt, entry, start, gateErr)
			}
		}

		// An image stream is kept whole so its images can be saved; anything
		// else keeps only the part the log can hold.
		captureBytes := requestCtx.LogBodyMaxBytes
		if deps.Images.Enabled() && IsImagePath(requestCtx.Path) {
			captureBytes = max(captureBytes, imagestore.MaxCaptureBytes)
		}
		stream := newSSEStream(ctx, response.Body, attempt, start, status, responseHeaders,
			requestCtx.LogBodyMaxBytes, captureBytes, entry, deps, policy, autoWeightEnabled, upstream.ID,
			prepared.upstreamBody, lead)
		stream.rememberResponse = requestCtx.RememberResponse
		attempt.streaming.Store(true)
		return &Response{Status: status, Headers: responseHeaders, Body: stream}, nil
	}

	bodyBytes, observation, err := readResponseBody(response.Body, response.ContentLength,
		start, attempt.extend, declaredStream)
	response.Body.Close()
	attempt.stop()
	if err != nil {
		clientGone := !attempt.Expired() && ctx.Err() != nil

		statusCode := int32(502)
		stage := FailureStageResponseBody
		switch {
		case clientGone:
			statusCode = 499
			stage = FailureStageClientCancelled
		case attempt.Expired():
			statusCode = 504
		}
		if !clientGone {
			deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
		}

		message := err.Error()
		entry := baseLogEntry(requestCtx, upstream, prepared, start)
		entry.StatusCode = &statusCode
		entry.SetFailure(stage, statusCode)
		// The headers did arrive; it was the body that failed. Recording them
		// here is what shows a channel that answers promptly and then stalls
		// mid-body, which is otherwise indistinguishable from one that never
		// answered at all.
		entry.UpstreamHeadersMs = headersMs
		entry.DurationMs = elapsedMs(start)
		entry.Error = &message
		requestCtx.logFailure(deps, entry)
		return nil, attemptFailure(statusCode)
	}

	succeeded := status >= 200 && status < 300
	// A 2xx body that is a stream can still end on an error event.
	var streamError *string
	if succeeded {
		streamError = observation.streamError
	}

	switch {
	case streamError != nil:
		if observation.streamErrorFault {
			deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
		}
	case succeeded:
		deps.AutoWeight.RecordSuccess(upstream.ID, autoWeightEnabled, policy)
		// Header arrival is the latency sample for a buffered answer: it is when
		// the channel started responding, which is independent of how long the
		// answer itself was. Total duration would rank a channel by the size of
		// the replies it happened to be asked for.
		deps.Latency.Record(upstream.ID, headersMs)
	case IsChannelFault(status):
		deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
	}

	responseSnapshot := SnapshotResponse(status, responseHeaders, deps.Images.Rewrite(bodyBytes),
		requestCtx.LogBodyMaxBytes)
	isStream := declaredStream || bytes.HasPrefix(bodyBytes, []byte("data:"))
	// A stream sent as text/plain is read as one too; parsed as JSON, its
	// usage came back empty and the request went unbilled.
	var usage TokenUsage
	var effort *string
	if isStream {
		usage = ExtractUsage(bodyBytes, "text/event-stream")
		effort = ExtractResponseReasoningEffort(bodyBytes, "text/event-stream")
	} else {
		usage, effort = summarizeJSONResponse(bodyBytes)
		if strings.Contains(strings.ToLower(contentType), "sse") {
			usage = ExtractUsage(bodyBytes, contentType)
		}
	}

	// A true streamed time-to-first-token is preferred; buffered detection is
	// only a fallback, and only for stream bodies.
	var firstTokenMs *int32
	if isStream {
		firstTokenMs = observation.firstTokenMs
		if firstTokenMs == nil && HasVisibleToken(bodyBytes) {
			firstTokenMs = elapsedMs(start)
		}
	}

	entry := baseLogEntry(requestCtx, upstream, prepared, start)
	statusCode := int32(status)
	entry.StatusCode = &statusCode
	entry.UpstreamHeadersMs = headersMs
	if streamError != nil {
		failed := int32(http.StatusBadGateway)
		entry.StatusCode = &failed
		entry.Error = streamError
	}
	entry.Stream = isStream
	entry.ResponseReasoningEffort = effort
	entry.PromptTokens = usage.PromptTokens
	entry.CompletionTokens = usage.CompletionTokens
	entry.TotalTokens = usage.TotalTokens
	entry.PromptCachedTokens = usage.PromptCachedTokens
	entry.CacheCreationTokens = usage.CacheCreationTokens
	entry.CompletionReasoningTokens = usage.CompletionReasoningTokens
	entry.FirstTokenMs = firstTokenMs
	entry.DurationMs = elapsedMs(start)
	if !succeeded {
		// The channel answered, and what it answered is a refusal. The stage says
		// the status is the whole story, which is what separates it from a channel
		// that could not be reached at all — both of which used to read as 502-ish
		// failures with nothing to tell them apart.
		entry.SetFailure(FailureStageUpstreamStatus, statusCode)
	}
	entry.UpstreamResponse = responseSnapshot
	entry.DownstreamResponse = responseSnapshot

	if status >= 200 && status < 300 && requestCtx.RememberResponse != nil {
		id := responseID(bodyBytes)
		if id == "" {
			id = observation.responseID
		}
		if id != "" {
			if err := requestCtx.RememberResponse(id); err != nil {
				failed := int32(http.StatusInternalServerError)
				entry.StatusCode = &failed
				entry.Error = ptrTo("could not preserve response account: " + err.Error())
				entry.SetFailure(FailureStageGateway, failed)
				requestCtx.logFailure(deps, entry)
				return nil, apperr.Internal("could not preserve response account")
			}
		}
	}

	// Scheduled when the body is closed rather than here. Here is before the
	// response has reached the client at all, so a client that leaves during
	// delivery would be recorded as having received what the upstream sent.
	return &Response{
		Status:  status,
		Headers: responseHeaders,
		Body:    newBufferedStream(ctx, bodyBytes, entry, deps, statusCode),
	}, nil
}

// logFirstEventFailure records a 2xx SSE stream that never produced an event and
// returns the error the caller reports.
//
// The status it writes is the one that describes who ended it, not the 2xx the
// upstream sent: a row saying 200 for a stream that delivered nothing is how the
// console came to show these as successes. The upstream's own status stays in the
// response snapshot. The caller hears the generic failure, not the transport
// error, which names the upstream.
func logFirstEventFailure(ctx context.Context, deps Deps, policy AutoWeightPolicy,
	upstream *models.UpstreamRow, autoWeightEnabled bool, attempt *attemptTimeout,
	entry LogEntry, start time.Time, cause error) error {
	clientGone := !attempt.Expired() && ctx.Err() != nil

	statusCode := int32(502)
	stage := FailureStageFirstEvent
	switch {
	case clientGone:
		statusCode = 499
		stage = FailureStageClientCancelled
	case attempt.Expired():
		// The channel accepted the request and then went quiet past its own
		// timeout, which is a gateway timeout however encouraging its header was.
		statusCode = 504
	}
	if !clientGone {
		deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
		deps.Metrics.RecordSSEUpstreamError()
	}

	message := cause.Error()
	entry.StatusCode = &statusCode
	entry.DurationMs = elapsedMs(start)
	entry.Error = &message
	entry.SetFailure(stage, statusCode)
	deps.LogWriter.Schedule(entry)

	return attemptFailure(statusCode)
}

// attemptFailure is what the caller is told about an attempt that got no
// answer. The transport's error names the upstream URL, query and all, which
// is the operator's to read in the log; returned as is, it went to whoever
// held a token. A timeout answers 504, as the log records it.
func attemptFailure(statusCode int32) error {
	if statusCode == http.StatusGatewayTimeout {
		return apperr.GatewayTimeout("the upstream did not respond in time")
	}
	return apperr.Upstream("the upstream request failed")
}

func buildUpstreamRequest(ctx context.Context, method string, prepared *PreparedRequest) (*http.Request, *uploadReplay, error) {
	var body io.Reader
	var replay *uploadReplay
	sent := prepared.upstreamBody
	size := len(sent.data)
	if sent.parts != nil {
		size = sent.size
	}
	if sent.parts != nil || size >= segmentedBodyMinBytes {
		replay = &uploadReplay{}
		replay.body.Store(&sent)
		body, _ = replay.open()
	} else if len(sent.data) > 0 {
		body = bytes.NewReader(sent.data)
	}

	request, err := http.NewRequestWithContext(ctx, method, prepared.URL, body)
	if err != nil {
		return nil, nil, apperr.Upstream(err.Error())
	}
	if replay != nil {
		request.ContentLength = int64(size)
		request.GetBody = replay.open
	}
	for name, value := range prepared.ForwardHeaders {
		if containsFold(HopByHopHeaders, name) {
			continue
		}
		request.Header.Set(name, value)
	}
	return markRelayRequest(request, prepared.Path), replay, nil
}

// baseLogEntry fills the fields every attempt reports, regardless of outcome.
//
// start is this attempt's timing origin, which is also what pre_upstream_ms is
// measured against: the interval it reports ends here, so it can be filled for
// every outcome including the ones that never reach the upstream.
func baseLogEntry(requestCtx RequestContext, upstream *models.UpstreamRow,
	prepared *PreparedRequest, start time.Time) LogEntry {
	upstreamID := upstream.ID
	upstreamName := upstream.Name
	var tokenID *int64
	var tokenName *string
	if requestCtx.DownstreamTokenID > 0 {
		tokenID = &requestCtx.DownstreamTokenID
		tokenName = &requestCtx.DownstreamTokenName
	}
	clientType := requestCtx.ClientType
	attemptIndex := requestCtx.AttemptIndex

	// nil rather than a pointer to "": the column means "not known", and an
	// empty string would render as a blank cell instead of a dash.
	var clientIP *string
	if requestCtx.ClientIP != "" {
		address := requestCtx.ClientIP
		clientIP = &address
	}
	var declaredClient *string
	if requestCtx.DeclaredClient != "" {
		name := requestCtx.DeclaredClient
		declaredClient = &name
	}

	entry := LogEntry{
		Method:                  requestCtx.Method,
		Path:                    requestCtx.Path,
		DownstreamTokenID:       tokenID,
		DownstreamTokenName:     tokenName,
		ClientIP:                clientIP,
		ClientType:              &clientType,
		DeclaredClient:          declaredClient,
		UpstreamID:              &upstreamID,
		UpstreamName:            &upstreamName,
		UpstreamKeyID:           requestCtx.UpstreamKeyID,
		UpstreamKeyName:         requestCtx.UpstreamKeyName,
		RequestID:               requestCtx.RequestID,
		Model:                   requestCtx.ForwardModel,
		RequestModel:            requestCtx.RequestModel,
		UpstreamModel:           requestCtx.ForwardModel,
		ReasoningEffort:         prepared.ReasoningEffort,
		UpstreamReasoningEffort: prepared.UpstreamReasoningEffort,
		DownstreamRequest:       prepared.DownstreamSnapshot,
		UpstreamRequest:         prepared.UpstreamSnapshot,
		AttemptIndex:            &attemptIndex,
		PreUpstreamMs:           preUpstreamMs(requestCtx.ReceivedAt, start),
		QuotaPeriodStamp:        requestCtx.QuotaPeriodStamp,
	}
	if requestCtx.RequestUID != "" {
		uid := requestCtx.RequestUID
		entry.RequestUID = &uid
	}
	return entry
}

// preUpstreamMs measures the gateway's own latency ahead of one attempt.
//
// A zero receivedAt means the caller does not sample it, which leaves the column
// NULL. A negative interval is clamped to zero rather than stored: the two
// instants come from the same clock, so the only way to get one is a caller that
// passed an origin from after the attempt began, and a negative duration in the
// waterfall would be read as a bug in the display instead of in the sample.
func preUpstreamMs(receivedAt, start time.Time) *int32 {
	if receivedAt.IsZero() {
		return nil
	}
	measured := int32(start.Sub(receivedAt).Milliseconds())
	if measured < 0 {
		measured = 0
	}
	return &measured
}

func elapsedMs(start time.Time) *int32 {
	measured := int32(time.Since(start).Milliseconds())
	return &measured
}

func flattenHeaders(headers http.Header) map[string]string {
	flattened := make(map[string]string, len(headers))
	for name, values := range headers {
		if len(values) > 0 {
			flattened[strings.ToLower(name)] = values[0]
		}
	}
	return flattened
}

// MaxUpstreamResponseBytes caps a buffered upstream response.
//
// The downstream request body is already bounded, but the response was not: a
// misbehaving or compromised channel could return a body large enough to exhaust
// the gateway's memory, and a handful of concurrent ones could do it outright.
// The limit is far above any real completion, so it only ever catches a channel
// that is not answering in good faith.
const MaxUpstreamResponseBytes = 128 << 20

// ErrUpstreamResponseTooLarge reports a buffered response that ran past the cap.
var ErrUpstreamResponseTooLarge = errors.New("upstream response exceeded the maximum buffered size")

// readResponseBody reads a full upstream body, observing possible SSE for
// time-to-first-token and errors. Plain JSON need not be scanned for lines.
// size is the declared length, or -1: a declared body is read into one buffer
// of that size, and one declared over the cap is refused unread.
//
// progress is called for each chunk, so the attempt's clock measures silence
// from the upstream rather than the total time a long body takes to arrive.
func readResponseBody(body io.Reader, size int64, start time.Time,
	progress func(), declaredStream bool) ([]byte, *sseObservation, error) {
	if size > MaxUpstreamResponseBytes {
		return nil, nil, ErrUpstreamResponseTooLarge
	}
	var collected bytes.Buffer
	if size > 0 {
		collected.Grow(int(size))
	}
	observation := &sseObservation{}
	measure := func() int32 { return int32(time.Since(start).Milliseconds()) }
	probing, plainJSON := !declaredStream, false

	buffer := make([]byte, 32*1024)
	for {
		read, err := body.Read(buffer)
		if read > 0 {
			if collected.Len()+read > MaxUpstreamResponseBytes {
				return nil, nil, ErrUpstreamResponseTooLarge
			}
			progress()
			chunk := buffer[:read]
			collected.Write(chunk)
			if probing {
				if first := bytes.TrimLeft(chunk, " \t\r\n"); len(first) > 0 {
					probing = false
					plainJSON = first[0] == '{' || first[0] == '['
					chunk = collected.Bytes()
				}
			}
			if !probing && !plainJSON {
				observation.observeChunk(chunk, measure)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
	}

	// The final partial line is observed too, keeping parity with buffered
	// detection.
	observation.finish(measure)
	return collected.Bytes(), observation, nil
}
