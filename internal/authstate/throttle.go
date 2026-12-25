// Package authstate 负责管理员认证的准入控制和凭证校验。
//
// 已校验令牌的缓存每次未命中，都要付出一次 Argon2id 校验：几十毫秒 CPU 和约
// 19 MiB 内存，而这时调用方还什么都没证明。靠这种办法猜出高熵令牌毫无希望，让
// 控制台忙不过来却不难，源源不断地发错误令牌就够了。
//
// 限制有三道，先用开销最小的：按客户端的退避；全局失败闸门，针对不断换地址的
// 调用方；排队等校验槽位的请求数上限。本机调用方不做按客户端的退避，失败计入
// 单独的一道闸门：这台机器本来就可信，而最该避免的，是远程攻击把管理员锁在
// 自己的控制台外面。
package authstate

import (
	"net/netip"
	"sync"
	"time"
)

const (
	// freeAttempts 是客户端在开始退避之前可以累积的失败次数。
	freeAttempts uint32 = 5
	// baseBackoff 是第一档退避时长，超过 freeAttempts 后每多失败一次就翻倍。
	baseBackoff = time.Second
	maxBackoff  = 60 * time.Second
	// clientResetAfter 是闲置期：客户端这么久没有新的失败，之前的连续失败就不再算。
	clientResetAfter = 15 * time.Minute
	// maxTrackedClients 限制跟踪的客户端数，靠不断换地址也不能让 map 无限增长。
	maxTrackedClients = 4096

	globalWindow = 60 * time.Second
	// globalThreshold 是每个 globalWindow 内允许的失败次数，达到后拒绝计入这道
	// 闸门的调用方。
	globalThreshold uint32 = 100
	globalCooldown         = 30 * time.Second
)

// ClientKind 区分能单独跟踪和不能单独跟踪的调用方。
type ClientKind int

const (
	// ClientLoopback 是本机的调用方，本来就可信。
	ClientLoopback ClientKind = iota
	// ClientRemote 是地址已知、且不在本机的调用方。
	ClientRemote
	// ClientUnknown 指服务端无法确定对端地址的请求。它们受全局闸门约束，但不能
	// 单独跟踪。
	ClientUnknown
)

// Client 标识是谁在请求。
type Client struct {
	Kind ClientKind
	Addr netip.Addr
}

// ClientFromAddr 给解析出来的对端地址归类。
func ClientFromAddr(addr netip.Addr) Client {
	if addr.IsLoopback() {
		return Client{Kind: ClientLoopback}
	}
	return Client{Kind: ClientRemote, Addr: addr}
}

// UnknownClient 表示地址解析不出来的调用方。
func UnknownClient() Client { return Client{Kind: ClientUnknown} }

// key 返回跟踪用的键；调用方无法跟踪时返回 false。
func (c Client) key() (netip.Addr, bool) {
	if c.Kind == ClientRemote {
		return c.Addr, true
	}
	return netip.Addr{}, false
}

type clientState struct {
	failures     uint32
	blockedUntil time.Time
	lastFailure  time.Time
}

type globalState struct {
	windowStart   time.Time
	failures      uint32
	cooldownUntil time.Time
}

// Throttle 限制还没证明身份的调用方触发校验的频率。
type Throttle struct {
	clientsMu sync.Mutex
	clients   map[netip.Addr]*clientState

	gatesMu sync.Mutex
	// remote 管来自本机之外、或地址解析不出来的调用方。
	remote globalState
	// loopback 管本机的调用方，单独计数。
	loopback globalState

	// now 可以替换，测试不必真的等待就能推进时间。
	now func() time.Time
}

func NewThrottle() *Throttle {
	now := time.Now()
	return &Throttle{
		clients:  map[netip.Addr]*clientState{},
		remote:   globalState{windowStart: now},
		loopback: globalState{windowStart: now},
		now:      time.Now,
	}
}

// gateFor 返回调用方的失败该计入哪道闸门。
//
// 本机单独计数，但并不豁免。当初豁免，是假定对端为本机就一定是管理员；网关一
// 放到同机的反向代理后面，这就不成立了：全世界的调用方都以 127.0.0.1 到达，完全
// 绕过闸门，攻击者和管理员令牌之间只剩 Argon2id 自身的开销。
//
// 计数分开而不合用，因为这正是当初豁免想保护的：远程的大量请求攻击控制台时，
// 不能把管理员也锁在外面。
//
// 调用方必须持有 gatesMu。
func (t *Throttle) gateFor(client Client) *globalState {
	if client.Kind == ClientLoopback {
		return &t.loopback
	}
	return &t.remote
}

// Admit 判断 client 此刻能否做一次 Argon2id 校验。
func (t *Throttle) Admit(client Client) bool {
	now := t.now()

	t.gatesMu.Lock()
	gate := t.gateFor(client)
	if !gate.cooldownUntil.IsZero() && now.Before(gate.cooldownUntil) {
		t.gatesMu.Unlock()
		return false
	}
	gate.cooldownUntil = time.Time{}
	t.gatesMu.Unlock()

	addr, ok := client.key()
	if !ok {
		return true
	}

	t.clientsMu.Lock()
	defer t.clientsMu.Unlock()
	state, tracked := t.clients[addr]
	if !tracked || state.blockedUntil.IsZero() {
		return true
	}
	return !now.Before(state.blockedUntil)
}

// RecordSuccess 清除客户端的连续失败。只在真正的 Argon2id 校验成功后调用，所以
// 拿得出有效令牌，就总能重新获得放行。
func (t *Throttle) RecordSuccess(client Client) {
	addr, ok := client.key()
	if !ok {
		return
	}
	t.clientsMu.Lock()
	defer t.clientsMu.Unlock()
	delete(t.clients, addr)
}

// RecordFailure 把一次校验失败记到客户端和全局闸门上。
func (t *Throttle) RecordFailure(client Client) {
	now := t.now()

	t.gatesMu.Lock()
	gate := t.gateFor(client)
	if now.Sub(gate.windowStart) >= globalWindow {
		gate.windowStart = now
		gate.failures = 0
	}
	gate.failures++
	if gate.failures >= globalThreshold {
		gate.cooldownUntil = now.Add(globalCooldown)
		gate.windowStart = now
		gate.failures = 0
	}
	t.gatesMu.Unlock()

	addr, ok := client.key()
	if !ok {
		return
	}

	t.clientsMu.Lock()
	defer t.clientsMu.Unlock()
	hasRoom := t.prune(now)
	state, tracked := t.clients[addr]
	if !tracked {
		if !hasRoom {
			// map 已满，占着位置的客户端都在 clientResetAfter 内失败过，或者还
			// 在受罚。这个调用方由所属的闸门约束，不去抢它们的位置。
			return
		}
		state = &clientState{lastFailure: now}
		t.clients[addr] = state
	}
	// 距上次失败满 clientResetAfter，这轮连续失败就算结束。原先要等 map 满了去
	// 清理时才会忘掉它，客户端几天前的失败还会算进来。
	if now.Sub(state.lastFailure) >= clientResetAfter {
		state.failures = 0
	}
	state.failures++
	state.lastFailure = now
	if delay, penalized := backoff(state.failures); penalized {
		state.blockedUntil = now.Add(delay)
	} else {
		state.blockedUntil = time.Time{}
	}
}

// backoff 返回连续第 failures 次失败要等多久。仍在免罚次数内时 penalized 为
// false。
func backoff(failures uint32) (time.Duration, bool) {
	if failures <= freeAttempts {
		return 0, false
	}
	exponent := failures - freeAttempts - 1
	if exponent >= 63 {
		return maxBackoff, true
	}
	delay := baseBackoff << exponent
	// exponent 远没到 63，移位结果就会溢出成负数，所以非正的结果一律当作到顶。
	if delay <= 0 || delay > maxBackoff {
		return maxBackoff, true
	}
	return delay, true
}

// prune 清掉已经沉寂的条目，返回是否还有位置再跟踪一个客户端。
//
// 清理后 map 仍是满的，说明流量来自许多不同的地址，而不是少数客户端反复重试，
// 这时该起作用的是闸门。绝不能靠清空 map 腾位置：那等于把所有受罚客户端的退避一
// 笔勾销，和应对地址洪泛的正确做法正好相反。
//
// 调用方必须持有 clientsMu。
func (t *Throttle) prune(now time.Time) bool {
	if len(t.clients) < maxTrackedClients {
		return true
	}
	for addr, state := range t.clients {
		quiet := now.Sub(state.lastFailure) >= clientResetAfter
		stillBlocked := !state.blockedUntil.IsZero() && now.Before(state.blockedUntil)
		if quiet && !stillBlocked {
			delete(t.clients, addr)
		}
	}
	return len(t.clients) < maxTrackedClients
}

// trackedClients 返回 map 的大小，供测试断言没有超过上限。
func (t *Throttle) trackedClients() int {
	t.clientsMu.Lock()
	defer t.clientsMu.Unlock()
	return len(t.clients)
}

// maxVerificationWaiters 限制排队等待校验槽位的请求数。再多下去，队列本身就会
// 放大攻击，所以多出来的调用方直接拒绝。
const maxVerificationWaiters = 8

// verificationQueue 限制唯一一个校验槽位的排队长度。
type verificationQueue struct {
	mu      sync.Mutex
	waiting int
	slot    chan struct{}
}

func newVerificationQueue() *verificationQueue {
	queue := &verificationQueue{slot: make(chan struct{}, 1)}
	queue.slot <- struct{}{}
	return queue
}

// enter 等待校验槽位。排队的请求已经太多时，release 为 nil。
func (q *verificationQueue) enter() (release func(), admitted bool) {
	q.mu.Lock()
	if q.waiting >= maxVerificationWaiters {
		q.mu.Unlock()
		return nil, false
	}
	q.waiting++
	q.mu.Unlock()

	<-q.slot

	q.mu.Lock()
	q.waiting--
	q.mu.Unlock()

	var once sync.Once
	return func() { once.Do(func() { q.slot <- struct{}{} }) }, true
}

// waitingCount 返回排队的请求数，供测试使用。
func (q *verificationQueue) waitingCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.waiting
}
