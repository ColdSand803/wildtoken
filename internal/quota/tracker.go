// Package quota 在请求尚在途时，限制令牌用量最多能超支多少。
package quota

import (
	"math"
	"sync"
)

// ProvisionalCost 是放行一个请求后、知道它的实际用量之前，先计入上限的数额。
//
// 请求花费多少，要等响应结束才知道，准入时只能先假设一个数。以前什么都不假设，
// 超支就没有边界：同时涌来的请求读到同一个累计值，看到同样的余量，全部放行。
// 计入一份暂估用量，剩余额度下能有多少请求在途就有了上限，超支才从「同时来多少
// 就超多少」变成有界的量。
//
// 这个数取一个普通请求的合理用量，不取最坏情况。太高会拒绝本来放得下的请求，
// 太低会放进额度承受不起的一批请求。
//
// 一个下游请求无论在上游尝试几次，都只计一份暂估用量。各次尝试依次进行，每次的
// 实际用量一知道就准确计入，所以暂估用量始终只代表正在跑的那次，已经结束的都按
// 实际花费算。
const ProvisionalCost int64 = 4096

// Tracker 记录令牌已经占用、但库里累计值还没反映的用量。
//
// 数据库看不到两种用量：还在跑的请求根本没有数字；已结束的请求，要到批量写入器
// 提交它的日志行时才入库。准入必须把两者都算上，否则会把已经花掉的额度再放出去。
//
// 计数器放在本进程里，网关其他的共享状态也都在这里：路由缓存、限速器，以及它
// 背后的 SQLite 文件，同样都是单进程的。
type Tracker struct {
	mu     sync.Mutex
	tokens map[int64]*outstanding
}

// outstanding 是一个令牌已经发生、但库里累计值还没跟上的用量。
type outstanding struct {
	// requests 是已放行但用量未知的请求数，每个按 ProvisionalCost 计算。
	requests int64
	// metered 是已知、但所在日志行还没提交的用量，所以库里的累计值仍然偏低。
	metered int64
}

func (o *outstanding) total() int64 {
	if o.requests > math.MaxInt64/ProvisionalCost {
		return math.MaxInt64
	}
	return saturatingAdd(o.metered, o.requests*ProvisionalCost)
}

func saturatingAdd(total, delta int64) int64 {
	return min(total, math.MaxInt64-delta) + delta
}

// NewTracker 返回一个没有任何未结用量的跟踪器。
func NewTracker() *Tracker {
	return &Tracker{tokens: map[int64]*outstanding{}}
}

// Reservation 是一个已放行请求在令牌额度上的预占。
//
// 零值什么都不占，不限额的令牌拿到的就是零值：没有额度要衡量，也就没有东西要跟踪。
type Reservation struct {
	tracker *Tracker
	tokenID int64
	held    bool
}

// Release 在请求结束后释放预占，不论结果如何。
//
// 没有预占时调用、重复调用都安全，处理函数在准入后直接 defer 即可。
func (r *Reservation) Release() {
	if r == nil || !r.held {
		return
	}
	r.held = false
	r.tracker.release(r.tokenID)
}

// Admit 对照令牌的上限判断能否放行请求，放行时为它预占额度。
//
// stored 是数据库里的累计值；limit 为 nil 表示不限额，总是放行。
//
// 放行的请求必须释放预占，且只释放一次。
func (t *Tracker) Admit(tokenID int64, stored int64, limit *int64) (Reservation, bool) {
	if limit == nil {
		return Reservation{}, true
	}
	if stored >= *limit {
		return Reservation{}, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	projected := stored
	entry := t.tokens[tokenID]
	if entry != nil {
		projected = saturatingAdd(stored, entry.total())
	}
	if projected >= *limit {
		return Reservation{}, false
	}

	if entry == nil {
		entry = &outstanding{}
		t.tokens[tokenID] = entry
	}
	entry.requests++
	return Reservation{tracker: t, tokenID: tokenID, held: true}, true
}

// Meter 记录已知但尚未提交的用量，让准入一直把它算在内，直到库里的累计值体现出来。
func (t *Tracker) Meter(tokenID int64, used int64) {
	if used <= 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	entry := t.tokens[tokenID]
	if entry == nil {
		entry = &outstanding{}
		t.tokens[tokenID] = entry
	}
	entry.metered = saturatingAdd(entry.metered, used)
}

// Settle 结清已经入库的用量：日志行提交之后，库里的累计值已包含它，不必再占着。
// 没能写入的不能结清，由日志写入器结转给后面的批。
func (t *Tracker) Settle(tokenID int64, used int64) {
	if used <= 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	entry := t.tokens[tokenID]
	if entry == nil {
		return
	}
	entry.metered = max(entry.metered-used, 0)
	t.discardIfIdle(tokenID, entry)
}

// Outstanding 返回令牌当前在库里累计值之外占着的用量。
func (t *Tracker) Outstanding(tokenID int64) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()

	entry := t.tokens[tokenID]
	if entry == nil {
		return 0
	}
	return entry.total()
}

// Tracked 返回还占着用量的令牌数，泄漏会在这个数上显现。
func (t *Tracker) Tracked() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.tokens)
}

func (t *Tracker) release(tokenID int64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	entry := t.tokens[tokenID]
	if entry == nil {
		return
	}
	entry.requests = max(entry.requests-1, 0)
	t.discardIfIdle(tokenID, entry)
}

// discardIfIdle 删除什么都没占的令牌，免得跟踪器为网关服务过的每个令牌都留一个条目。
func (t *Tracker) discardIfIdle(tokenID int64, entry *outstanding) {
	if entry.requests == 0 && entry.metered == 0 {
		delete(t.tokens, tokenID)
	}
}
