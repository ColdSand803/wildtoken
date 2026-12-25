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

// bareError 是中转往自己一直保活的流里直接写的错误。
const bareError = `{"error":{"message":"upstream error: do request failed","type":"new_api_error","param":"","code":"do_request_failed"}}`

// framed 通过 errorFramer 读一个流，每次读 chunk 字节。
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

// 协议不同，客户端读错误的事件也不同；裸错误的字节不管怎么切开，都要变成对应
// 协议的那个事件。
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

// 只有独占一行的错误才改写，其余内容原样送达。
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
	// 等正文剩余部分时，扣住的字节有上限。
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

// 上游中途断开，要在它已发来的内容之后再报告。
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

// 流以裸错误结尾就如实记成失败，不管它没交付出去，还是根本没扣住过。以前记成
// 200，还给渠道加了健康分。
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

// 请求太长、模型装不下，是请求自己的问题：把原因告诉客户端，渠道继续参与路由。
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
