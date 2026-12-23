package models

import (
	"encoding/json"
	"strings"
)

// RequestLogOut is the list representation of a proxied request.
type RequestLogOut struct {
	ID                  int64   `json:"id"`
	CreatedAt           string  `json:"created_at"`
	Method              string  `json:"method"`
	Path                string  `json:"path"`
	DownstreamTokenID   *int64  `json:"downstream_token_id"`
	DownstreamTokenName *string `json:"downstream_token_name"`
	// ClientIP is null on rows written before the column existed.
	ClientIP   *string `json:"client_ip"`
	ClientType string  `json:"client_type"`
	// DeclaredClient is the client named in X-Real-Client; null when the caller
	// named none, and on rows from before the column existed.
	DeclaredClient *string `json:"declared_client"`
	UpstreamID     *int64  `json:"upstream_id"`
	UpstreamName   *string `json:"upstream_name"`
	// UpstreamKeyID and UpstreamKeyName name the channel key the request used:
	// 0 and "" for a channel without keys, or a row from before them.
	UpstreamKeyID             int64   `json:"upstream_key_id"`
	UpstreamKeyName           string  `json:"upstream_key_name"`
	Model                     *string `json:"model"`
	RequestModel              *string `json:"request_model"`
	UpstreamModel             *string `json:"upstream_model"`
	ReasoningEffort           *string `json:"reasoning_effort"`
	UpstreamReasoningEffort   *string `json:"upstream_reasoning_effort"`
	ResponseReasoningEffort   *string `json:"response_reasoning_effort"`
	Stream                    int32   `json:"stream"`
	StatusCode                *int32  `json:"status_code"`
	PromptTokens              *int32  `json:"prompt_tokens"`
	CompletionTokens          *int32  `json:"completion_tokens"`
	TotalTokens               *int32  `json:"total_tokens"`
	PromptCachedTokens        *int32  `json:"prompt_cached_tokens"`
	CacheCreationTokens       *int32  `json:"cache_creation_tokens"`
	CompletionReasoningTokens *int32  `json:"completion_reasoning_tokens"`
	DurationMs                *int32  `json:"duration_ms"`
	FirstTokenMs              *int32  `json:"first_token_ms"`
	// RequestUID groups the rows one downstream request's successive upstream
	// attempts produced. NULL on rows written before it was sampled.
	RequestUID *string `json:"request_uid"`
	// AttemptIndex is 0 for a request's first upstream attempt. NULL means the
	// row never reached an upstream attempt at all — a rejection or an abort in
	// the handler — which is distinct from 0.
	AttemptIndex *int32 `json:"attempt_index"`
	// PreUpstreamMs is the gateway's own latency before this attempt's upstream
	// call: body read, routing, rate-limit admission, preparation, and on a retry
	// every earlier attempt plus its backoff. Read it together with
	// AttemptIndex; it is not queue time.
	PreUpstreamMs *int32 `json:"pre_upstream_ms"`
	// UpstreamHeadersMs is the attempt-relative moment the upstream response
	// headers arrived, on the same origin as FirstTokenMs and DurationMs.
	UpstreamHeadersMs *int32 `json:"upstream_headers_ms"`
	// FailureStage names where this attempt broke: request_build, connect,
	// upstream_status, first_event, response_body, stream, client_cancelled,
	// no_route, rate_limited or gateway. NULL means the attempt succeeded, and
	// also covers rows written before the field existed.
	FailureStage *string `json:"failure_stage"`
	// FailureRetryable is the gateway's verdict at the time: whether this failure
	// class is one another channel may be given. It is stored rather than derived
	// so a later policy edit cannot rewrite why a request stopped after one
	// attempt. NULL alongside a NULL FailureStage.
	//
	// It says nothing about whether a retry actually happened: the attempt budget
	// may have been spent, or no other channel may have been routable. Read it
	// with AttemptIndex and RequestUID for that.
	FailureRetryable *bool   `json:"failure_retryable"`
	Error            *string `json:"error"`
	// RequestID is shared by the rows of one downstream request; null outside
	// the proxy path and on rows from before it existed.
	RequestID *int64 `json:"request_id"`
	// Retried marks a failed attempt that another attempt replaced: it is not
	// how the request ended.
	Retried bool `json:"retried"`
}

// RequestLogDetailOut flattens RequestLogOut and adds the captured payloads.
type RequestLogDetailOut struct {
	RequestLogOut
	// Attempts are the rows of the same request, oldest first, this one among
	// them; absent when the request took a single attempt.
	Attempts           []RequestLogOut `json:"attempts,omitempty"`
	DownstreamRequest  json.RawMessage `json:"downstream_request"`
	UpstreamRequest    json.RawMessage `json:"upstream_request"`
	UpstreamResponse   json.RawMessage `json:"upstream_response"`
	DownstreamResponse json.RawMessage `json:"downstream_response"`
}

// MarshalJSON flattens the embedded log fields alongside the payloads, matching
// serde's `#[serde(flatten)]` output.
func (d RequestLogDetailOut) MarshalJSON() ([]byte, error) {
	base, err := json.Marshal(d.RequestLogOut)
	if err != nil {
		return nil, err
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	for key, value := range map[string]json.RawMessage{
		"downstream_request":  d.DownstreamRequest,
		"upstream_request":    d.UpstreamRequest,
		"upstream_response":   d.UpstreamResponse,
		"downstream_response": d.DownstreamResponse,
	} {
		if value == nil {
			value = json.RawMessage("null")
		}
		merged[key] = value
	}
	return json.Marshal(merged)
}

type RequestLogCursorOut struct {
	CreatedAt string `json:"created_at"`
	ID        int64  `json:"id"`
}

// ActiveRequestOut is a request the gateway is still proxying, so the console
// can show it before there is a log row to show.
//
// The field names match RequestLogOut where they mean the same thing, so the
// console's channel, token, model, and reasoning-effort formatters read either
// shape. What is missing is what only exists once the request is over: status,
// usage, and duration. ElapsedMs stands in for the last of those, measured by
// the server so a browser with a skewed clock still counts from the right
// place.
//
// ResponseReasoningEffort has no counterpart here for the same reason: it is
// read out of an answer that has not arrived.
type ActiveRequestOut struct {
	ID                  int64   `json:"id"`
	StartedAt           string  `json:"started_at"`
	ElapsedMs           int64   `json:"elapsed_ms"`
	Method              string  `json:"method"`
	Path                string  `json:"path"`
	DownstreamTokenID   *int64  `json:"downstream_token_id"`
	DownstreamTokenName *string `json:"downstream_token_name"`
	ClientIP            *string `json:"client_ip"`
	ClientType          string  `json:"client_type"`
	DeclaredClient      *string `json:"declared_client"`
	UpstreamID          *int64  `json:"upstream_id"`
	UpstreamName        *string `json:"upstream_name"`
	// UpstreamKeyID and UpstreamKeyName name the key the current attempt uses,
	// as on RequestLogOut.
	UpstreamKeyID   int64   `json:"upstream_key_id"`
	UpstreamKeyName string  `json:"upstream_key_name"`
	Model           *string `json:"model"`
	RequestModel    *string `json:"request_model"`
	UpstreamModel   *string `json:"upstream_model"`
	// ReasoningEffort is what the caller asked for; UpstreamReasoningEffort is
	// what the channel's effort mapping rewrote it into. Both are known once the
	// upstream request has been prepared.
	ReasoningEffort         *string `json:"reasoning_effort"`
	UpstreamReasoningEffort *string `json:"upstream_reasoning_effort"`
	// Attempt counts how many channels this request has been handed to. It is
	// zero until routing picks the first one.
	Attempt int32 `json:"attempt"`
}

type RequestLogPage struct {
	Items   []RequestLogOut `json:"items"`
	HasMore bool            `json:"has_more"`
	// Active is only filled on the newest page: an in-flight request has no
	// cursor position, so it would be an intruder on any other one.
	Active []ActiveRequestOut `json:"active,omitempty"`
	// ActiveTotal counts everything in flight, which Active does not: that list
	// is capped, so concurrency has to be read from here.
	ActiveTotal int                  `json:"active_total"`
	RecentRPM   int64                `json:"recent_rpm"`
	RecentTPM   int64                `json:"recent_tpm"`
	NextCursor  *RequestLogCursorOut `json:"next_cursor,omitempty"`
}

type TokenUsageWindowOut struct {
	TotalTokens int64 `json:"total_tokens"`
	// PromptTokens is the total input/prompt tokens in the window.
	PromptTokens int64 `json:"prompt_tokens"`
	// PromptCachedTokens counts cache-hit/read input tokens. Cache creation and
	// write tokens are not hits.
	PromptCachedTokens int64 `json:"prompt_cached_tokens"`
	// RequestCount counts requests with a recorded token total, retained for the
	// token usage card hint.
	RequestCount int64 `json:"request_count"`
	// AllRequestCount counts every request log in the window, including errors
	// and responses without usage.
	AllRequestCount int64 `json:"all_request_count"`
}

type TokenUsageStatsOut struct {
	Today      TokenUsageWindowOut `json:"today"`
	OneDay     TokenUsageWindowOut `json:"one_day"`
	SevenDays  TokenUsageWindowOut `json:"seven_days"`
	ThirtyDays TokenUsageWindowOut `json:"thirty_days"`
	AllTime    TokenUsageWindowOut `json:"all_time"`
	Range      string              `json:"range,omitempty"`
	RangeLabel string              `json:"range_label,omitempty"`
}

type RequestLogTopItemOut struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
	// ID is present for channel rankings grouped by `upstream_id`.
	ID *int64 `json:"id,omitempty"`
	// AvgDurationMs and ErrorRate attach latency and failure context to
	// request-count rankings: which models feel slow or fail, beyond how
	// often they are called. Absent on token rankings.
	AvgDurationMs *float64 `json:"avg_duration_ms,omitempty"`
	ErrorRate     *float64 `json:"error_rate,omitempty"`
}

type RequestLogTopStatsOut struct {
	Window string `json:"window"`
	// Models ranks by request count. Kept as `models` for API compatibility.
	Models []RequestLogTopItemOut `json:"models"`
	// Channels ranks by request count. Kept as `channels` for API compatibility.
	Channels      []RequestLogTopItemOut `json:"channels"`
	ModelTokens   []RequestLogTopItemOut `json:"model_tokens"`
	ChannelTokens []RequestLogTopItemOut `json:"channel_tokens"`
	Tokens        []RequestLogTopItemOut `json:"tokens"`
	TokenTokens   []RequestLogTopItemOut `json:"token_tokens"`
}

type TestRequest struct {
	Path string `json:"path"`
	// KeyID tests one key, disabled or not; 0 the first enabled.
	KeyID int64 `json:"key_id"`
}

// Validate keeps the probe path to something that can be appended to a base URL.
//
// The path is concatenated onto the channel's base URL, so a query string or
// fragment here lands in the middle of the request rather than where it was
// written — the same reason ValidateBaseURL refuses them on the other side of
// the join. Dot segments are refused because the upstream, not this service,
// resolves them, which makes the request reach a path the operator did not name.
func (t *TestRequest) Validate() error {
	path := strings.TrimSpace(t.Path)
	if path == "" {
		return nil
	}
	if len(path) > 512 {
		return ErrString("path must be at most 512 bytes")
	}
	if strings.ContainsAny(path, "?#") {
		return ErrString("path must not carry a query string or fragment")
	}
	if strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ErrString("path must not contain control characters")
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return ErrString("path must not contain . or .. segments")
		}
	}
	t.Path = path
	return nil
}

// DefaultTestRequest supplies the `/v1/models` default for an absent path.
func DefaultTestRequest() TestRequest {
	return TestRequest{Path: "/v1/models"}
}

type ModelListOut struct {
	Models []string `json:"models"`
}

type ModelFetchIn struct {
	BaseURL        string            `json:"base_url"`
	APIKey         *string           `json:"api_key"`
	ExtraHeaders   map[string]string `json:"extra_headers"`
	TimeoutSeconds *float64          `json:"timeout_seconds"`
	// UpstreamID and KeyID name a stored key to sign in with when APIKey is
	// blank: the edit form shows saved keys only as names.
	UpstreamID int64 `json:"upstream_id"`
	KeyID      int64 `json:"key_id"`
}
