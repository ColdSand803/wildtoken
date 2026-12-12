package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

func replayFixture() []byte {
	return []byte(`{"model":"old-long-model","reasoning_effort":"low","stream":true,"messages":[{"content":"` +
		strings.Repeat("\u754c", 32<<10) + `"}],"stream_options":{"include_obfuscation":false}}`)
}

func TestLargeRewriteReplaysAcrossRedirects(t *testing.T) {
	raw := replayFixture()
	mappings := map[string]string{"low": "high"}
	model := ptrTo("m")
	want := PrepareUpstreamBody(raw, model, "chat/completions", mappings)
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, err := io.ReadAll(r.Body)
				if err != nil || r.Method != http.MethodPost || r.ContentLength != int64(len(want)) || !bytes.Equal(got, want) {
					t.Errorf("%s: got %s with length %d, read %d bytes; err=%v", r.URL, r.Method, r.ContentLength, len(got), err)
				}
				if r.URL.RawQuery == "" {
					http.Redirect(w, r, "?replay=1", status)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer upstream.Close()
			row := models.UpstreamRow{BaseURL: upstream.URL, ExtraHeaders: "{}", EffortMappings: `{"low":"high"}`}
			prepared, err := PrepareRequest(nil, &row, http.MethodPost, "chat/completions", "", model, raw, 150)
			if err != nil {
				t.Fatal(err)
			}
			if prepared.upstreamBody.parts == nil || prepared.upstreamBody.data != nil {
				t.Fatal("large rewrite did not use segments")
			}
			for _, part := range prepared.upstreamBody.parts {
				if part.start >= 0 && &part.data[0] != &raw[part.start] {
					t.Fatal("an unchanged segment was copied")
				}
			}
			request, replay, err := buildUpstreamRequest(t.Context(), http.MethodPost, prepared)
			if err != nil || replay == nil || request.GetBody == nil {
				t.Fatalf("request is not replayable: %v", err)
			}
			response, err := upstream.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("unexpected status %d", response.StatusCode)
			}
		})
	}
}

func TestSegmentedRequestSnapshotsMatchContiguousCapture(t *testing.T) {
	raw := replayFixture()
	parsed, err := ParseRequestBody(nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"m", strings.Repeat("\u754c", 30)} {
		sent, _, err := parsed.prepare(&model, "chat/completions", nil)
		if err != nil || sent.parts == nil {
			t.Fatalf("prepare: %v, no segments", err)
		}
		for _, budget := range []int{0, 1, 12, 20, 91, 92, 93, 1024, len(raw) - 1, len(raw), sent.size, 2 * len(raw)} {
			t.Run(fmt.Sprintf("%d/%d", len(model), budget), func(t *testing.T) {
				original, forwarded := sent.capturePair(raw, budget)
				if len(original.Data) > 0 && original.Truncated && &original.Data[0] == &raw[0] {
					t.Fatal("truncated snapshot retains the upload")
				}
				for _, entry := range []struct {
					got, want []byte
				}{
					{requestSnapshot("POST", "/down", nil, original).JSON(), SnapshotRequest("POST", "/down", nil, raw, budget).JSON()},
					{requestSnapshot("POST", "/up", nil, forwarded).JSON(), SnapshotRequest("POST", "/up", nil, sent.bytes(), budget).JSON()},
				} {
					if !bytes.Equal(entry.got, entry.want) {
						t.Fatal("segmented capture changed the snapshot")
					}
				}
			})
		}
	}

	database := loggingTestDB(t)
	sent, _, err := parsed.prepare(ptrTo("m"), "chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	original, forwarded := sent.capturePair(raw, 18000)
	up := requestSnapshot("POST", "/up", nil, forwarded)
	records, err := insertLogs(t.Context(), database, []LogEntry{{Method: "POST", Path: "/v1/chat/completions",
		DownstreamRequest: requestSnapshot("POST", "/down", nil, original), UpstreamRequest: up}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, found, err := db.GetLogSnapshot(t.Context(), database, records[0].event.Log.ID, db.LogSnapshotUpstreamRequest)
	if err != nil || !found || !bytes.Equal(snapshot, up.JSON()) {
		t.Fatalf("segmented snapshot did not round-trip: found=%v err=%v", found, err)
	}
}

func TestSSEReleasesRequestAfterFinalUsage(t *testing.T) {
	raw := replayFixture()
	parsed, err := ParseRequestBody(nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	sent, _, err := parsed.prepare(ptrTo("m"), "messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	stream := sseStream{requestCtx: context.Background(), requestBody: sent, capture: newResponseCapture(0), observation: &sseObservation{}}
	stream.observeChunk([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7,\"output_tokens\":1}}}\n\n"))
	if stream.requestBody.parts == nil || stream.observation.finalUsageSeen {
		t.Fatal("partial usage released the request")
	}
	stream.observeChunk([]byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4}}\n\n"))
	if stream.requestBody.parts != nil || stream.requestBody.data != nil || !stream.observation.finalUsageSeen {
		t.Fatal("final usage retained the request")
	}
}

func TestSegmentedPromptEstimateUsesTheForwardedBody(t *testing.T) {
	raw := replayFixture()
	parsed, err := ParseRequestBody(nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	model := strings.Repeat("mapped model ", 40)
	sent, _, err := parsed.prepare(&model, "chat/completions", nil)
	if err != nil || sent.parts == nil {
		t.Fatalf("prepare: %v, no segments", err)
	}
	stream := sseStream{requestBody: sent, observation: &sseObservation{}}
	got := stream.estimateUsage(TokenUsage{})
	want := clampTokens(estimateRequestTokens(PrepareUpstreamBody(raw, &model, "chat/completions", nil)))
	if got.PromptTokens == nil || *got.PromptTokens != want || int64(want) == estimateRequestTokens(raw) {
		t.Fatalf("estimated prompt = %v, want %d based on the rewritten body", got.PromptTokens, want)
	}
}
