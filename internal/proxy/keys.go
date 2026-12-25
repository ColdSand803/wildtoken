package proxy

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// 遭拒的 Key 冷却 10 秒，连续遭拒每次翻倍，最长 5 分钟：10、20、40、80、160、300。
const (
	keyCooldownBase = 10 * time.Second
	keyCooldownMax  = 5 * time.Minute
)

// KeyPicker 把每个渠道的请求分摊到它的各把 Key 上，并让上游拒绝过的 Key 冷却。
// 两者都只存在内存里：重启就忘，代价是每把坏 Key 多遭拒一次。nil 的 KeyPicker
// 取第一把没有遭拒的 Key，什么也不记。
type KeyPicker struct {
	mu      sync.Mutex
	next    map[int64]uint64   // 渠道 id → 轮换位置
	benched map[int64]keyBench // Key id → 连续遭拒记录
	now     func() time.Time
}

type keyBench struct {
	refusals int
	until    time.Time
}

func NewKeyPicker() *KeyPicker {
	return &KeyPicker{next: map[int64]uint64{}, benched: map[int64]keyBench{}, now: time.Now}
}

// Pick 按轮换顺序返回渠道的下一把 Key，跳过 refused 排除的，优先选不在冷却的。
// 冷却中的也好过没有，这时 benched 为 true，表示只剩这种；refused 排除了所有
// Key 时 ok 为 false。每次调用都推进轮换，同时到达的请求从不同的 Key 开始。
func (p *KeyPicker) Pick(upstreamID int64, keys []models.UpstreamKey,
	refused map[int64]bool) (key models.UpstreamKey, benched, ok bool) {
	if len(keys) == 0 {
		return models.UpstreamKey{}, false, false
	}
	if p == nil {
		for _, candidate := range keys {
			if !refused[candidate.ID] {
				return candidate, false, true
			}
		}
		return models.UpstreamKey{}, false, false
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	start := p.next[upstreamID]
	p.next[upstreamID] = start + 1

	now := p.now()
	for i := range keys {
		candidate := keys[(start+uint64(i))%uint64(len(keys))]
		if refused[candidate.ID] {
			continue
		}
		if !ok {
			key, ok = candidate, true
		}
		if !p.sittingOutLocked(candidate.ID, now) {
			return candidate, false, true
		}
	}
	return key, ok, ok
}

// HasFresh 判断除 refused 外是否还有不在冷却的 Key，即值不值得留在这个渠道换
// 一把 Key。
func (p *KeyPicker) HasFresh(keys []models.UpstreamKey, refused map[int64]bool) bool {
	if p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
	}
	for _, key := range keys {
		if !refused[key.ID] && (p == nil || !p.sittingOutLocked(key.ID, p.now())) {
			return true
		}
	}
	return false
}

// Bench 让遭拒的 Key 冷却。上游给了 retryAfter 时按它计，不再翻倍，上限不变。
func (p *KeyPicker) Bench(keyID int64, retryAfter time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	bench := p.benched[keyID]
	bench.refusals++
	wait := keyCooldownBase << min(bench.refusals-1, 5)
	if retryAfter > 0 {
		wait = retryAfter
	}
	bench.until = p.now().Add(min(wait, keyCooldownMax))
	p.benched[keyID] = bench
}

// Clear 在 Key 成功处理一个请求后，清除它的遭拒记录。
func (p *KeyPicker) Clear(keyID int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.benched, keyID)
}

// Remaining 返回 Key 还要冷却多久，不在冷却时为 0。
func (p *KeyPicker) Remaining(keyID int64) time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(p.benched[keyID].until.Sub(p.now()), 0)
}

func (p *KeyPicker) sittingOutLocked(keyID int64, now time.Time) bool {
	return now.Before(p.benched[keyID].until)
}

// KeyRefused 判断状态码是否该归咎于 Key 而不是渠道：凭证遭拒，或背后的账号额度用完。
func KeyRefused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden ||
		status == http.StatusTooManyRequests
}

// RetryAfter 读取 Retry-After 头，值可以是秒数或日期；没有时返回 0。
func RetryAfter(headers map[string]string) time.Duration {
	value := strings.TrimSpace(headers["retry-after"])
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		return max(time.Duration(seconds)*time.Second, 0)
	}
	if when, err := http.ParseTime(value); err == nil {
		return max(time.Until(when), 0)
	}
	return 0
}
