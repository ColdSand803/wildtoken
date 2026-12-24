package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"math/rand"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// bareError is what a relay wrote into a stream it had kept alive.
const bareError = `{"error":{"message":"upstream error: do request failed","type":"new_api_error","param":"","code":"do_request_failed"}}`

// framed reads a stream through an errorFramer, chunk bytes at a time.
func framed(t *testing.T, path, stream string, chunk int) (string, *sseObservation) {
	t.Helper()
	observation := &sseObservation{}
	framer := &errorFramer{
		ReadCloser: io.NopCloser(strings.NewReader(stream)), path: path, observation: observation,
	}
	var output bytes.Buffer
	buffer := make([]byte, chunk)
	for {
		read, err := framer.Read(buffer)
		output.Write(buffer[:read])
		if err == io.EOF {
			return output.String(), observation
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Each protocol's clients read errors from an event of their own, however the
// bytes of the bare one were split.
func TestABareErrorBecomesAnEventOfTheProtocol(t *testing.T) {
	cases := []struct {
		name, path, body, want string
		charged                bool
	}{
		{"chat", "chat/completions", bareError,
			`data: {"error":{"code":"do_request_failed","message":"the upstream request failed: upstream error: do request failed","param":"","type":"server_error"}}`, true},
		{"responses", "responses", bareError,
			"event: error\n" + `data: {"code":"do_request_failed","error":{"code":"do_request_failed","message":"the upstream request failed: upstream error: do request failed","param":"","type":"server_error"},"message":"the upstream request failed: upstream error: do request failed","param":"","type":"error"}`, true},
		{"messages", "messages", `{"type":"error","error":{"type":"new_api_error","message":"no answer"}}`,
			"event: error\n" + `data: {"error":{"code":"new_api_error","message":"the upstream request failed: no answer","type":"api_error"},"type":"error"}`, true},
		{"request's fault", "messages", `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`,
			"event: error\n" + `data: {"error":{"message":"prompt is too long","type":"invalid_request_error"},"type":"error"}`, false},
		{"over several lines", "completions", "{\r\n  \"error\": {\n    \"message\": \"{busy}\",\n    \"type\": \"rate_limit_error\"\n  }\n}",
			`data: {"error":{"message":"the upstream request failed: {busy}","type":"rate_limit_error"}}`, true},
		{"message alone", "chat/completions", `{"error":"no answer"}`,
			`data: {"error":{"code":"","message":"the upstream request failed: no answer","type":"server_error"}}`, true},
		{"no message", "chat/completions", `{"error":{"code":503}}`,
			`data: {"error":{"code":503,"message":"the upstream request failed","type":"server_error"}}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, after := ": PING\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\n", "\n\ndata: [DONE]\n\n"
			for _, rest := range []string{"", after} {
				stream := before + tc.body + rest
				for chunk := 1; chunk <= len(stream); chunk++ {
					got, observation := framed(t, tc.path, stream, chunk)
					if want := before + tc.want + "\n\n" + rest; got != want {
						t.Fatalf("read %d bytes at a time:\ngot  %q\nwant %q", chunk, got, want)
					}
					if observation.upstreamFault != tc.charged {
						t.Fatalf("upstream's fault = %v, want %v", observation.upstreamFault, tc.charged)
					}
				}
			}
		})
	}
}

// Whatever is not an error on a line of its own arrives as it was sent.
func TestAnythingButABareErrorPassesUnchanged(t *testing.T) {
	streams := map[string]string{
		"braces in events":  "data: {\"a\":\"{\"}\n\n: {\"error\":{}}\n\nevent: x\ndata: {\"error\":{\"message\":\"framed\"}}\n\n",
		"a whole reply":     `{"id":"1","choices":[]}`,
		"no error in it":    "data: 1\n\n{\"error\":null}\n",
		"cut short":         ": PING\n\n" + bareError[:40],
		"not JSON":          "{oops}\n\ndata: 1\n\n",
		"after another one": "{\"id\":1}\n" + bareError,
		"nothing":           "",
	}
	for name, stream := range streams {
		t.Run(name, func(t *testing.T) {
			for chunk := 1; chunk <= len(stream)+1; chunk++ {
				if got, _ := framed(t, "chat/completions", stream, chunk); got != stream {
					t.Fatalf("read %d bytes at a time: got %q, want it unchanged", chunk, got)
				}
			}
		})
	}
	// Only so much is held back waiting for the rest of a body.
	endless := `{"error":"` + strings.Repeat("x", 2*bareErrorMaxBytes) + `"}`
	if got, _ := framed(t, "chat/completions", endless, 4<<10); got != endless {
		t.Errorf("a body past the cap came back changed, %d bytes of %d", len(got), len(endless))
	}
	if got, _ := framed(t, "images/generations", bareError, 9); got != bareError {
		t.Errorf("framed an error of a protocol it does not know: %q", got)
	}
}

func TestStreamsPassUnchangedHoweverTheyAreSplit(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	pieces := []string{"data: ", "event: x", ": note", "{", "}", "\n", "\n", "\r\n", "\"error\"", ":", "一", "id: 3"}
	for range 3000 {
		var stream strings.Builder
		for range random.Intn(30) {
			stream.WriteString(pieces[random.Intn(len(pieces))])
		}
		sent := stream.String()
		if got, _ := framed(t, "messages", sent, 1+random.Intn(12)); got != sent {
			t.Fatalf("got %q, want %q", got, sent)
		}
	}
}

// The upstream breaking off is reported after what it sent.
func TestAFailedReadIsReportedAfterTheBytesBeforeIt(t *testing.T) {
	for _, sent := range []string{"data: 1\n\n", bareError, bareError[:20]} {
		framer := &errorFramer{
			ReadCloser: io.NopCloser(io.MultiReader(strings.NewReader(sent), iotest.ErrReader(io.ErrClosedPipe))),
			path:       "images/generations", observation: &sseObservation{},
		}
		got, err := io.ReadAll(framer)
		if string(got) != sent || err != io.ErrClosedPipe {
			t.Errorf("got %q and %v, want %q and the read's own error", got, err, sent)
		}
	}
}

// Undelivered or not held back at all, a stream ending on a bare error is
// logged as the failure it is. It was logged as a 200, and its channel credited.
func TestABareErrorIsLoggedAsAFailure(t *testing.T) {
	harness := newProxyHarness(t)
	server := sseUpstream(t, 0, ": PING\n\n", `{"type":"error",`+bareError[1:])
	response, upstream := harness.streamFrom(t, server, 1, 0)
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	data, found := strings.CutPrefix(string(body), ": PING\n\nevent: error\ndata: ")
	var event struct {
		Type  string
		Error struct{ Type, Code, Message string }
	}
	if err := json.Unmarshal([]byte(data), &event); !found || err != nil {
		t.Fatalf("delivered %q (%v), want an error event", body, err)
	}
	if event.Type != "error" || event.Error.Type != "api_error" ||
		event.Error.Code != "do_request_failed" || !strings.Contains(event.Error.Message, "do request failed") {
		t.Errorf("delivered %+v, want the relay's error", event)
	}

	row := harness.onlyRow(t)
	want := "upstream reported an error in the stream: do_request_failed: " +
		"the upstream request failed: upstream error: do request failed"
	if row.status != http.StatusBadGateway || row.errText != want {
		t.Errorf("logged %+v, want a 502 %q", row, want)
	}
	score := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy()).Score
	if score >= MaxHealthScore {
		t.Error("the channel was not charged")
	}
}

// Too long for the model is the request's own doing: the client is told, and
// the channel stays in routing.
func TestABareErrorOfTheRequestIsNotCharged(t *testing.T) {
	harness := newProxyHarness(t)
	server := sseUpstream(t, time.Millisecond, ": PING\n\n",
		`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`)
	response, upstream := harness.streamFrom(t, server, 1, 0)
	if response.Prime(nil) {
		t.Fatal("the prime succeeded")
	}
	response.Retry()

	row := harness.onlyRow(t)
	if row.status != http.StatusBadGateway || !row.retried || !strings.HasSuffix(row.errText, "prompt is too long") {
		t.Errorf("logged %+v, want the retried attempt and its reason", row)
	}
	score := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy()).Score
	if score != MaxHealthScore {
		t.Errorf("health = %d, want untouched by the request's own error", score)
	}
}
