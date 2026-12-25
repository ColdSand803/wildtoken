package proxy

import (
	"context"
	"sync"
	"testing"
)

// 在途请求那一行显示调用方声明的客户端，和之后的日志行一致；没声明就留 null。
func TestActiveRequestCarriesTheDeclaredClient(t *testing.T) {
	registry := NewActiveRegistry()
	named := registry.Begin("POST", "responses")
	named.SetClientType("pi")
	named.SetDeclaredClient("evo")
	unnamed := registry.Begin("POST", "responses")
	unnamed.SetDeclaredClient("")

	for _, entry := range registry.Snapshot().Requests {
		switch entry.ID {
		case named.id:
			if entry.DeclaredClient == nil || *entry.DeclaredClient != "evo" || entry.ClientType != "pi" {
				t.Errorf("named request: declared %v, client type %q", entry.DeclaredClient, entry.ClientType)
			}
		case unnamed.id:
			if entry.DeclaredClient != nil {
				t.Errorf("unnamed request declared %q", *entry.DeclaredClient)
			}
		}
	}
}

func TestActiveRegistryCancelsOnlyLiveRequests(t *testing.T) {
	registry := NewActiveRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	request := registry.BeginCancelable("POST", "chat/completions", cancel)

	if !registry.Cancel(request.id) {
		t.Fatal("a live request was not cancelled")
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("the request context was not cancelled")
	}

	request.Release()
	if registry.Cancel(request.id) {
		t.Fatal("a released request was cancelled")
	}
}

func TestActiveRegistryTracksRequestUntilRelease(t *testing.T) {
	registry := NewActiveRegistry()

	if snapshot := registry.Snapshot(); len(snapshot.Requests) != 0 {
		t.Fatalf("expected an empty registry, got %d requests", len(snapshot.Requests))
	}

	request := registry.Begin("POST", "chat/completions")
	request.SetDownstreamToken(7, "laptop")
	request.SetClientType("codex")
	model := "gpt-5"
	request.SetModel(&model)
	forward := "gpt-5-mini"
	request.SetUpstream(3, "openrouter", &forward)

	requests := registry.Snapshot().Requests
	if len(requests) != 1 {
		t.Fatalf("expected 1 in-flight request, got %d", len(requests))
	}
	entry := requests[0]
	if entry.ClientType != "codex" || entry.Attempt != 1 {
		t.Fatalf("unexpected entry: client=%q attempt=%d", entry.ClientType, entry.Attempt)
	}
	if entry.DownstreamTokenID == nil || *entry.DownstreamTokenID != 7 {
		t.Fatalf("downstream token was not recorded: %+v", entry.DownstreamTokenID)
	}
	if entry.UpstreamID == nil || *entry.UpstreamID != 3 {
		t.Fatalf("upstream was not recorded: %+v", entry.UpstreamID)
	}
	// Model 取转发的模型，不取请求的模型，和日志行的口径一致。
	if entry.Model == nil || *entry.Model != forward {
		t.Fatalf("expected the forwarded model, got %+v", entry.Model)
	}
	if entry.RequestModel == nil || *entry.RequestModel != model {
		t.Fatalf("expected the requested model to be retained, got %+v", entry.RequestModel)
	}
	if entry.StartedAt == "" || entry.ElapsedMs < 0 {
		t.Fatalf("unexpected timing: started=%q elapsed=%d", entry.StartedAt, entry.ElapsedMs)
	}

	// 两个思考强度在调用上游之前就已知道，要的就是这一点：请求思考好几分钟时，
	// 思考期间就该看得到用的是什么强度。
	requested, rewritten := "high", "xhigh"
	request.SetReasoningEffort(&requested, &rewritten)
	requests = registry.Snapshot().Requests
	if requests[0].ReasoningEffort == nil || *requests[0].ReasoningEffort != requested {
		t.Fatalf("requested effort was not recorded: %+v", requests[0].ReasoningEffort)
	}
	if requests[0].UpstreamReasoningEffort == nil ||
		*requests[0].UpstreamReasoningEffort != rewritten {
		t.Fatalf("rewritten effort was not recorded: %+v", requests[0].UpstreamReasoningEffort)
	}

	request.Release()
	if snapshot := registry.Snapshot(); len(snapshot.Requests) != 0 {
		t.Fatalf("expected the released request to be gone, got %d", len(snapshot.Requests))
	}
}

func TestActiveRegistryCountsRetriedChannels(t *testing.T) {
	registry := NewActiveRegistry()

	request := registry.Begin("POST", "chat/completions")
	request.SetUpstream(1, "first", nil)
	request.SetKey(5, "key-a")

	requests := registry.Snapshot().Requests
	if requests[0].UpstreamKeyID != 5 || requests[0].UpstreamKeyName != "key-a" {
		t.Fatalf("key was not recorded: %d %q", requests[0].UpstreamKeyID, requests[0].UpstreamKeyName)
	}

	// 第二个渠道没有 Key，不能还显示着第一个渠道的 Key。
	request.SetUpstream(2, "second", nil)
	request.SetKey(0, "")

	requests = registry.Snapshot().Requests
	if len(requests) != 1 {
		t.Fatalf("a retried request must stay one entry, got %d", len(requests))
	}
	if requests[0].Attempt != 2 {
		t.Fatalf("expected attempt 2, got %d", requests[0].Attempt)
	}
	if requests[0].UpstreamName == nil || *requests[0].UpstreamName != "second" {
		t.Fatalf("expected the current channel, got %+v", requests[0].UpstreamName)
	}
	if requests[0].UpstreamKeyID != 0 || requests[0].UpstreamKeyName != "" {
		t.Fatalf("the previous key stayed: %d %q", requests[0].UpstreamKeyID, requests[0].UpstreamKeyName)
	}
}

// 有的 goroutine 还没发现请求已经结束，它迟到的更新不能把条目放回来，否则控制台
// 会一直挂着一行清不掉的请求。
func TestActiveRegistryIgnoresUpdatesAfterRelease(t *testing.T) {
	registry := NewActiveRegistry()

	request := registry.Begin("POST", "chat/completions")
	request.Release()
	request.SetClientType("codex")
	request.SetUpstream(9, "late", nil)

	if snapshot := registry.Snapshot(); len(snapshot.Requests) != 0 {
		t.Fatalf("a released request was resurrected: %d entries", len(snapshot.Requests))
	}
}

func TestActiveRegistryVersionMovesOnlyOnChange(t *testing.T) {
	registry := NewActiveRegistry()

	start := registry.Version()
	request := registry.Begin("GET", "models")
	afterBegin := registry.Version()
	if afterBegin == start {
		t.Fatal("registering a request must advance the version")
	}
	if registry.Version() != afterBegin {
		t.Fatal("reading the version must not advance it")
	}

	request.SetClientType("codex")
	afterUpdate := registry.Version()
	if afterUpdate == afterBegin {
		t.Fatal("an update must advance the version")
	}

	request.Release()
	if registry.Version() == afterUpdate {
		t.Fatal("releasing a request must advance the version")
	}
}

func TestActiveRegistryOrdersNewestFirst(t *testing.T) {
	registry := NewActiveRegistry()

	older := registry.Begin("POST", "chat/completions")
	newer := registry.Begin("POST", "messages")
	// 同一瞬间到达的按 id 排，id 是按到达顺序分配的。
	requests := registry.Snapshot().Requests
	if len(requests) != 2 {
		t.Fatalf("expected 2 in-flight requests, got %d", len(requests))
	}
	if requests[0].Path != "messages" {
		t.Fatalf("expected the newest request first, got %q", requests[0].Path)
	}

	older.Release()
	newer.Release()
}

// 列表有上限，总数没有：控制台若拿列表长度当并发数，到了上限就停在那里不动了。
func TestActiveSnapshotReportsTheTotalBehindTheCappedList(t *testing.T) {
	registry := NewActiveRegistry()

	const overflow = ActiveSnapshotLimit + 25
	for range overflow {
		registry.Begin("POST", "chat/completions")
	}

	snapshot := registry.Snapshot()
	if len(snapshot.Requests) != ActiveSnapshotLimit {
		t.Fatalf("expected the list to stop at %d, got %d",
			ActiveSnapshotLimit, len(snapshot.Requests))
	}
	if snapshot.Total != overflow {
		t.Fatalf("expected a total of %d, got %d", overflow, snapshot.Total)
	}
}

// 在网关里，Begin、各个 Set 方法、Release 和 Snapshot 跑在不同的 goroutine 上：
// 每个请求一个，每条控制台连接再加一个。
func TestActiveRegistryIsSafeUnderConcurrency(t *testing.T) {
	registry := NewActiveRegistry()

	var waiting sync.WaitGroup
	for range 32 {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			request := registry.Begin("POST", "chat/completions")
			request.SetClientType("codex")
			request.SetUpstream(1, "upstream", nil)
			registry.Snapshot()
			request.Release()
		}()
	}
	for range 4 {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			for range 64 {
				registry.Snapshot()
				registry.Version()
				registry.Len()
			}
		}()
	}
	waiting.Wait()

	if registry.Len() != 0 {
		t.Fatalf("every request was released, but %d remain", registry.Len())
	}
}

// 没有装配登记表时，调用方也不必为此多写分支。
func TestNilActiveRegistryIsInert(t *testing.T) {
	var registry *ActiveRegistry

	request := registry.Begin("POST", "chat/completions")
	request.SetDownstreamToken(1, "token")
	request.SetClientType("codex")
	request.SetModel(nil)
	request.SetUpstream(1, "upstream", nil)
	request.SetReasoningEffort(nil, nil)
	request.Release()

	snapshot := registry.Snapshot()
	if snapshot.Version != 0 || snapshot.Requests != nil || snapshot.Total != 0 {
		t.Fatalf("a nil registry must report nothing: %+v", snapshot)
	}
	if registry.Len() != 0 || registry.Version() != 0 {
		t.Fatal("a nil registry must report nothing")
	}
}
