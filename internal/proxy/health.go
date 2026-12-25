// Package proxy 把下游请求路由到上游提供商。
package proxy

import (
	"math"
	"sync"
	"time"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// MaxHealthScore 是上游近期没有失败时的健康分。
const MaxHealthScore int64 = 100

// AutoWeightPolicy 是可在运行时配置的健康分调整策略。
type AutoWeightPolicy struct {
	FailurePenalty    int64
	SuccessIncrement  int64
	RecoveryIncrement int64
	RecoveryInterval  time.Duration
}

// NewAutoWeightPolicy 根据管理员可修改的设置生成策略。
func NewAutoWeightPolicy(settings *models.RuntimeSettings) AutoWeightPolicy {
	interval := settings.AutoWeightRecoveryIntervalSeconds
	if interval < 1 {
		interval = 1
	}
	return AutoWeightPolicy{
		FailurePenalty:    settings.AutoWeightFailurePenalty,
		SuccessIncrement:  settings.AutoWeightSuccessIncrement,
		RecoveryIncrement: settings.AutoWeightRecoveryIncrement,
		RecoveryInterval:  time.Duration(interval) * time.Second,
	}
}

type healthState struct {
	score          int64
	lastAdjustedAt time.Time
}

// HealthSnapshot 是路由看到的单个上游的健康状况。
type HealthSnapshot struct {
	Score                    int64
	RoutingWeight            uint64
	EffectiveWeight          float64
	RecoveryRemainingSeconds *int64
}

// AutoWeightManager 在内存里记录每个上游的健康分。
//
// 没有条目就是满分，所以从不失败的上游没有任何跟踪开销，恢复到满分的条目也会删掉。
type AutoWeightManager struct {
	mu     sync.Mutex
	states map[int64]*healthState
	// now 可以替换，测试不必真的等待就能推进时间。
	now func() time.Time
}

func NewAutoWeightManager() *AutoWeightManager {
	return &AutoWeightManager{
		states: map[int64]*healthState{},
		now:    time.Now,
	}
}

// recoverHealth 按已经过去的完整恢复周期数给健康分加分。
func recoverHealth(state *healthState, policy AutoWeightPolicy, now time.Time) {
	if state.score >= MaxHealthScore || policy.RecoveryIncrement == 0 {
		return
	}
	intervalSeconds := int64(policy.RecoveryInterval / time.Second)
	if intervalSeconds <= 0 {
		return
	}
	elapsed := now.Sub(state.lastAdjustedAt)
	if elapsed < 0 {
		return
	}
	intervals := int64(elapsed/time.Second) / intervalSeconds
	if intervals == 0 {
		return
	}
	state.score = min(state.score+policy.RecoveryIncrement*intervals, MaxHealthScore)
	state.lastAdjustedAt = state.lastAdjustedAt.
		Add(time.Duration(intervalSeconds*intervals) * time.Second)
}

func (m *AutoWeightManager) RecordFailure(upstreamID int64, autoWeightEnabled bool, policy AutoWeightPolicy) {
	if !autoWeightEnabled {
		return
	}
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.states[upstreamID]
	if !ok {
		state = &healthState{score: MaxHealthScore, lastAdjustedAt: now}
		m.states[upstreamID] = state
	}
	recoverHealth(state, policy, now)
	state.score = max(state.score-policy.FailurePenalty, 0)
	if policy.FailurePenalty > 0 {
		// 健康分已为零时再失败，恢复周期从头计起。
		state.lastAdjustedAt = now
	}
	if state.score == MaxHealthScore {
		delete(m.states, upstreamID)
	}
}

func (m *AutoWeightManager) RecordSuccess(upstreamID int64, autoWeightEnabled bool, policy AutoWeightPolicy) {
	if !autoWeightEnabled {
		return
	}
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.states[upstreamID]
	if !ok {
		return
	}
	recoverHealth(state, policy, now)
	previous := state.score
	state.score = min(state.score+policy.SuccessIncrement, MaxHealthScore)
	if state.score != previous {
		state.lastAdjustedAt = now
	}
	if state.score == MaxHealthScore {
		delete(m.states, upstreamID)
	}
}

// Snapshot 返回上游当前应得的路由权重。
func (m *AutoWeightManager) Snapshot(upstreamID, weight int64, autoWeightEnabled bool, policy AutoWeightPolicy) HealthSnapshot {
	baseWeight := uint64(max(weight, 0))
	if !autoWeightEnabled {
		return HealthSnapshot{
			Score:           MaxHealthScore,
			RoutingWeight:   baseWeight * uint64(MaxHealthScore),
			EffectiveWeight: float64(max(weight, 0)),
		}
	}

	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()

	score := MaxHealthScore
	var recoveryRemaining *int64
	if state, ok := m.states[upstreamID]; ok {
		recoverHealth(state, policy, now)
		score = state.score
		if state.score == 0 && policy.RecoveryIncrement > 0 {
			elapsed := now.Sub(state.lastAdjustedAt)
			remaining := policy.RecoveryInterval - elapsed
			if remaining < 0 {
				remaining = 0
			}
			seconds := int64(math.Ceil(float64(remaining) / float64(time.Second)))
			recoveryRemaining = &seconds
		}
		if state.score == MaxHealthScore {
			delete(m.states, upstreamID)
		}
	}

	return HealthSnapshot{
		Score:                    score,
		RoutingWeight:            baseWeight * uint64(score),
		EffectiveWeight:          float64(max(weight, 0)) * float64(score) / float64(MaxHealthScore),
		RecoveryRemainingSeconds: recoveryRemaining,
	}
}

// Reset 丢弃上游的健康记录，恢复为满分。
func (m *AutoWeightManager) Reset(upstreamID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.states, upstreamID)
}

// setLastAdjustedAt 把条目的调整时间改早，供测试检验随时间恢复的逻辑。
func (m *AutoWeightManager) setLastAdjustedAt(upstreamID int64, lastAdjustedAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if state, ok := m.states[upstreamID]; ok {
		state.lastAdjustedAt = lastAdjustedAt
	}
}
