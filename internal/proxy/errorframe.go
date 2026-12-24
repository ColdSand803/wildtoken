package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// bareErrorMaxBytes caps what is held back of a bare JSON body that is still
// incomplete. An error needs far less.
const bareErrorMaxBytes = 64 << 10

// errorFramer passes a stream through, turning an error the upstream wrote as
// a bare JSON body into the event the path's protocol reports errors with.
//
// A relay that keeps a stream alive with comments has sent its 200 by the time
// it fails. Some then write the body they would have sent with a 502 into the
// stream, as new-api did before it framed them:
//
//	: PING
//
//	{"error":{"message":"do request failed","type":"new_api_error","code":"do_request_failed"}}
//
// No SSE parser reads that line. The client saw a stream cut short and sent
// the same request again, even one refused for being too long, and the log
// recorded the last such attempt as a 200.
type errorFramer struct {
	io.ReadCloser
	path        string
	observation *sseObservation

	// midLine is set while the last byte read did not end its line.
	midLine bool
	// bare is what has arrived of a line starting with a brace, which no line
	// of SSE does. settled is set once it has been judged; what follows it
	// passes through.
	bare    []byte
	settled bool

	// ready is handed over before reading on, and err, how that read ended,
	// after it.
	ready []byte
	err   error
}

func (f *errorFramer) Read(buffer []byte) (int, error) {
	if len(f.ready) > 0 {
		read := copy(buffer, f.ready)
		f.ready = f.ready[read:]
		return read, nil
	}
	if f.err != nil {
		return 0, f.err
	}

	read, err := f.ReadCloser.Read(buffer)
	if f.settled {
		return read, err
	}
	passed := 0
	if f.bare == nil {
		if passed = f.bareStart(buffer[:read]); passed < 0 {
			return read, err
		}
	}
	// Reading nothing for now is allowed, and lets the caller's clock follow
	// the upstream rather than this loop.
	f.bare = append(f.bare, buffer[passed:read]...)
	f.err = err
	f.settle(err != nil)
	return passed, nil
}

// bareStart finds the first line that starts with a brace, or -1.
func (f *errorFramer) bareStart(chunk []byte) int {
	for start := 0; start < len(chunk); {
		if !f.midLine && chunk[start] == '{' {
			return start
		}
		end := bytes.IndexByte(chunk[start:], '\n')
		f.midLine = end < 0
		if f.midLine {
			break
		}
		start += end + 1
	}
	return -1
}

// settle judges the bare body once it is complete, too long to be an error, or
// all there will be. Anything but an error is handed over as it came.
func (f *errorFramer) settle(ended bool) {
	decoder := json.NewDecoder(bytes.NewReader(f.bare))
	var body jsonValue
	err := decoder.Decode(&body)
	if errors.Is(err, io.ErrUnexpectedEOF) && !ended && len(f.bare) < bareErrorMaxBytes {
		return
	}

	f.settled = true
	f.ready, f.bare = f.bare, nil
	if err != nil {
		return
	}
	if event := f.frame(body); event != nil {
		f.ready = append(event, f.ready[decoder.InputOffset():]...)
	}
}

// requestErrorTypes are the types Anthropic and OpenAI document for a request,
// or the account behind it, being turned down. Sent again it fares no better.
var requestErrorTypes = map[string]bool{
	"invalid_request_error": true,
	"request_too_large":     true,
	"authentication_error":  true,
	"permission_error":      true,
	"not_found_error":       true,
	"billing_error":         true,
	"insufficient_quota":    true,
}

// serverErrorTypes are the types they document for a failure of their own.
var serverErrorTypes = map[string]bool{
	"server_error":        true,
	"api_error":           true,
	"overloaded_error":    true,
	"timeout_error":       true,
	"rate_limit_error":    true,
	"rate_limit_exceeded": true,
}

// frame renders an error body as an event of the path's protocol, or nil when
// the body reports no error or the protocol has no event known here.
//
// The status went missing with the framing, and a client told only "no answer"
// gave up on a failure it had retried as a dropped connection. So unless the
// request is at fault, the error says whose failure it is: in the words this
// gateway uses, which Pi retries on, and, when its type is one only the relay
// defines, in the protocol's own type. The code then still names what it was.
func (f *errorFramer) frame(body jsonValue) []byte {
	details := objectAt(body, "error")
	if message, ok := body["error"].(string); ok {
		details = jsonValue{"message": message}
	}
	if details == nil {
		return nil
	}

	name, serverError, payload := "", "server_error", jsonValue{"error": details}
	switch {
	case models.IsAnthropicMessages(f.path):
		name, serverError = "error", "api_error"
	case f.path == "responses":
		name = "error"
	case f.path != "chat/completions" && f.path != "completions":
		return nil
	}

	if kind, _ := details["type"].(string); !requestErrorTypes[kind] {
		if !serverErrorTypes[kind] {
			if code := details["code"]; code == nil || code == "" {
				details["code"] = kind
			}
			details["type"] = serverError
		}
		reason := upstreamRequestFailed
		if message, _ := details["message"].(string); message != "" {
			reason += ": " + message
		}
		details["message"] = reason
		f.observation.upstreamFault = true
	}

	if name != "" {
		payload["type"] = name
	}
	if f.path == "responses" {
		// OpenAI documents these at the top level and sends them nested; a
		// client reads one or the other.
		for _, field := range []string{"code", "message", "param"} {
			payload[field] = details[field]
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	event := "data: " + string(data) + "\n\n"
	if name != "" {
		event = "event: " + name + "\n" + event
	}
	return []byte(event)
}
