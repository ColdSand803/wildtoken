package proxy

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// ActiveSnapshotLimit 限制一次在途请求快照的条数。
//
// 控制台先显示最新的请求，一页就已超出管理员会看的量。负载高时网关同时在途的
// 请求可能远多于此，每秒为每个查看者全部序列化一遍，是没人需要的开销。
const ActiveSnapshotLimit = 200

// ActiveRegistry 保存正在代理的请求。
//
// 请求从到达到日志行提交，这段时间只能在这里看到它；流式回答值得关注的时间全在
// 这一段。这里什么都不持久化，重启会丢掉整个集合。这样没有问题，因为重启也会
// 结束其中的所有请求。
type ActiveRegistry struct {
	mu      sync.Mutex
	nextID  int64
	entries map[int64]*ActiveRequest
	// version 每次改动都递增，订阅者不用比对快照，就能分清「什么都没变」和
	// 「全都变了」。
	version uint64
}

func NewActiveRegistry() *ActiveRegistry {
	return &ActiveRegistry{entries: map[int64]*ActiveRequest{}}
}

// ActiveRequest 是一个已登记的请求。所有字段都在登记表的锁内读取：代理
// goroutine 写它们的同时，控制台连接在读。
type ActiveRequest struct {
	registry  *ActiveRegistry
	id        int64
	startedAt time.Time

	method                  string
	path                    string
	downstreamTokenID       *int64
	downstreamTokenName     *string
	clientIP                *string
	clientType              string
	declaredClient          *string
	cancel                  context.CancelFunc
	upstreamID              *int64
	upstreamName            *string
	upstreamKeyID           int64
	upstreamKeyName         string
	model                   *string
	requestModel            *string
	upstreamModel           *string
	reasoningEffort         *string
	upstreamReasoningEffort *string
	attempt                 int32
	released                bool
}

// Begin 登记一个请求，返回代理过程中用来更新它的句柄。
//
// 登记表为 nil 时返回 nil 句柄，句柄的所有方法都容忍 nil，所以没装登记表的
// 调用方不必另写分支。
func (r *ActiveRegistry) Begin(method, path string) *ActiveRequest {
	return r.BeginCancelable(method, path, nil)
}

// BeginCancelable 登记一个请求，并附上用来中断它的函数。登记表为 nil 时返回 nil
// 句柄，句柄的所有方法都容忍 nil。
func (r *ActiveRegistry) BeginCancelable(method, path string, cancel context.CancelFunc) *ActiveRequest {
	if r == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.nextID++
	request := &ActiveRequest{
		registry:   r,
		id:         r.nextID,
		startedAt:  time.Now(),
		method:     method,
		path:       path,
		clientType: "unknown",
		cancel:     cancel,
	}
	r.entries[request.id] = request
	r.version++
	return request
}

// ActiveSnapshot 是在途请求集合的一次读数。
//
// Total 统计全部在途请求，Requests 最多 ActiveSnapshotLimit 条。控制台显示并发数
// 要读这个计数，不能数列表长度，否则网关忙到超过上限时，数字会恰好停在上限不动。
type ActiveSnapshot struct {
	Version  uint64
	Total    int
	Requests []models.ActiveRequestOut
}

// Snapshot 返回当前集合，最新的在前，并附上取快照时的版本号和实际总数。
func (r *ActiveRegistry) Snapshot() ActiveSnapshot {
	if r == nil {
		return ActiveSnapshot{}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	requests := make([]models.ActiveRequestOut, 0, len(r.entries))
	for _, entry := range r.entries {
		requests = append(requests, entry.snapshotLocked(now))
	}
	// 时间相同时再按 id 排。id 按到达顺序分配，所以同一毫秒开始的两个请求，在各
	// 次快照里顺序保持不变。
	sort.Slice(requests, func(i, j int) bool {
		if requests[i].ElapsedMs != requests[j].ElapsedMs {
			return requests[i].ElapsedMs < requests[j].ElapsedMs
		}
		return requests[i].ID > requests[j].ID
	})
	total := len(requests)
	if len(requests) > ActiveSnapshotLimit {
		requests = requests[:ActiveSnapshotLimit]
	}
	return ActiveSnapshot{Version: r.version, Total: total, Requests: requests}
}

// Version 返回当前的改动计数，供订阅者判断有没有必要重发。
func (r *ActiveRegistry) Version() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.version
}

// Len 返回在途请求数。
func (r *ActiveRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// Cancel 中断一个仍在登记表里的请求。
func (r *ActiveRegistry) Cancel(id int64) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	request, ok := r.entries[id]
	if !ok || request.cancel == nil {
		r.mu.Unlock()
		return false
	}
	cancel := request.cancel
	r.mu.Unlock()

	cancel()
	return true
}

func (a *ActiveRequest) snapshotLocked(now time.Time) models.ActiveRequestOut {
	return models.ActiveRequestOut{
		ID:                      a.id,
		StartedAt:               a.startedAt.UTC().Format(models.TimestampFormat),
		ElapsedMs:               now.Sub(a.startedAt).Milliseconds(),
		Method:                  a.method,
		Path:                    a.path,
		DownstreamTokenID:       a.downstreamTokenID,
		DownstreamTokenName:     a.downstreamTokenName,
		ClientIP:                a.clientIP,
		ClientType:              a.clientType,
		DeclaredClient:          a.declaredClient,
		UpstreamID:              a.upstreamID,
		UpstreamName:            a.upstreamName,
		UpstreamKeyID:           a.upstreamKeyID,
		UpstreamKeyName:         a.upstreamKeyName,
		Model:                   a.model,
		RequestModel:            a.requestModel,
		UpstreamModel:           a.upstreamModel,
		ReasoningEffort:         a.reasoningEffort,
		UpstreamReasoningEffort: a.upstreamReasoningEffort,
		Attempt:                 a.attempt,
	}
}

// update 在登记表的锁内执行一次改动，并递增版本号。
//
// 句柄释放后，迟到的更新一律忽略：控制台已得知该条目消失，不能让它重新出现。
func (a *ActiveRequest) update(mutate func()) {
	if a == nil {
		return
	}

	a.registry.mu.Lock()
	defer a.registry.mu.Unlock()

	if a.released {
		return
	}
	mutate()
	a.registry.version++
}

// SetDownstreamToken 记录请求通过认证后的调用方。
func (a *ActiveRequest) SetDownstreamToken(tokenID int64, tokenName string) {
	a.update(func() {
		a.downstreamTokenID = &tokenID
		a.downstreamTokenName = &tokenName
	})
}

// SetClientIP 记录调用方的地址。
func (a *ActiveRequest) SetClientIP(address string) {
	if address == "" {
		return
	}
	a.update(func() { a.clientIP = &address })
}

// SetClientType 记录识别出的下游客户端类型。
func (a *ActiveRequest) SetClientType(clientType string) {
	a.update(func() { a.clientType = clientType })
}

// SetDeclaredClient 记录调用方在 X-Real-Client 里声明的客户端。
func (a *ActiveRequest) SetDeclaredClient(name string) {
	if name == "" {
		return
	}
	a.update(func() { a.declaredClient = &name })
}

// SetModel 记录调用方请求的模型。
func (a *ActiveRequest) SetModel(model *string) {
	a.update(func() {
		a.model = model
		a.requestModel = model
	})
}

// SetUpstream 记录本次尝试交给了哪个渠道，并把尝试次数加一。
//
// 有了次数，重试才能在发生时就看得见：没有它，已经换到第三个渠道的请求，和首次
// 尝试就很慢的请求看不出区别。
//
// 上次尝试的 Key 随渠道一起清掉，新的由 SetKey 写入。
func (a *ActiveRequest) SetUpstream(upstreamID int64, upstreamName string, forwardModel *string) {
	a.update(func() {
		a.upstreamID = &upstreamID
		a.upstreamName = &upstreamName
		a.upstreamKeyID = 0
		a.upstreamKeyName = ""
		a.upstreamModel = forwardModel
		if forwardModel != nil {
			a.model = forwardModel
		}
		a.attempt++
	})
}

// SetKey 记录本次尝试使用的渠道 Key；渠道没有 Key 时为 0 和 ""。
func (a *ActiveRequest) SetKey(keyID int64, keyName string) {
	a.update(func() {
		a.upstreamKeyID = keyID
		a.upstreamKeyName = keyName
	})
}

// SetReasoningEffort 记录调用方请求的思考强度，以及渠道映射改写后的强度。
//
// 上游请求准备好时两者就已确定，那时还没调用上游。所以思考几分钟的请求，在途时
// 就能看到所用的强度，不必等结束后才知道。
func (a *ActiveRequest) SetReasoningEffort(request, upstream *string) {
	a.update(func() {
		a.reasoningEffort = request
		a.upstreamReasoningEffort = upstream
	})
}

// Release 把请求移出集合，可以重复调用。
//
// 必须在响应送达之后调用，不能在上游应答时就调用：流式回答只要还在写给下游，就
// 仍然在途，而这一段正是值得看的。
func (a *ActiveRequest) Release() {
	if a == nil {
		return
	}

	a.registry.mu.Lock()
	defer a.registry.mu.Unlock()

	if a.released {
		return
	}
	a.released = true
	a.cancel = nil
	delete(a.registry.entries, a.id)
	a.registry.version++
}
