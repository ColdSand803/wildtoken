package quota

import (
	"math"
	"sync"
	"testing"
)

func limitOf(value int64) *int64 { return &value }

func TestTrackerAdmitsWithinBudget(t *testing.T) {
	tracker := NewTracker()

	reservation, ok := tracker.Admit(1, 100, limitOf(1000))
	if !ok {
		t.Fatal("a token well inside its limit should be admitted")
	}
	if held := tracker.Outstanding(1); held != ProvisionalCost {
		t.Fatalf("outstanding = %d, want one provisional charge", held)
	}

	reservation.Release()
	if tracked := tracker.Tracked(); tracked != 0 {
		t.Fatalf("expected the reservation to be released, %d tokens still held", tracked)
	}
}

func TestTrackerRefusesExhaustedQuota(t *testing.T) {
	tracker := NewTracker()

	_, ok := tracker.Admit(1, 1000, limitOf(1000))
	if ok {
		t.Fatal("a token at its limit should be refused")
	}
	// 拒绝不预占额度，所以不会挡住下一个请求。
	if tracked := tracker.Tracked(); tracked != 0 {
		t.Fatalf("a refused request left %d tokens held", tracked)
	}
}

func TestTrackerDoesNotWrapNearTheIntegerLimit(t *testing.T) {
	tracker := NewTracker()
	limit := limitOf(math.MaxInt64)
	reservation, ok := tracker.Admit(1, *limit-1, limit)
	if !ok {
		t.Fatal("the first request should fit")
	}
	defer reservation.Release()
	if _, ok := tracker.Admit(1, *limit-1, limit); ok {
		t.Fatal("adding a reservation overflowed the stored usage")
	}
	tracker.Meter(1, math.MaxInt64-1)
	tracker.Meter(1, 2)
	if got := tracker.Outstanding(1); got != math.MaxInt64 {
		t.Fatalf("outstanding = %d, want saturating usage", got)
	}
}

func TestTrackerBoundsBurstAdmission(t *testing.T) {
	tracker := NewTracker()
	limit := limitOf(10 * ProvisionalCost)

	// 只对照库里累计值的检查看不到这一点：同时涌来的请求读到同一个累计值，各自
	// 看到的余量其实已经给了别的请求。
	admitted := 0
	reservations := make([]Reservation, 0, 100)
	for range 100 {
		reservation, ok := tracker.Admit(1, 0, limit)
		if !ok {
			continue
		}
		admitted++
		reservations = append(reservations, reservation)
	}

	if admitted != 10 {
		t.Fatalf("expected the provisional charge to cap a burst at 10, got %d", admitted)
	}

	for i := range reservations {
		reservations[i].Release()
	}
	if tracked := tracker.Tracked(); tracked != 0 {
		t.Fatalf("expected every reservation to be released, %d tokens still held", tracked)
	}
}

func TestTrackerHoldsMeteredUsageUntilSettled(t *testing.T) {
	tracker := NewTracker()
	limit := limitOf(1000)

	reservation, ok := tracker.Admit(1, 0, limit)
	if !ok {
		t.Fatal("the first request should be admitted")
	}
	tracker.Meter(1, 1000)
	reservation.Release()

	// 日志行还没提交，库里的累计值仍是零。已知的用量在入库之前，必须挡住下一个请求。
	if _, ok := tracker.Admit(1, 0, limit); ok {
		t.Fatal("metered usage was not weighed against the limit")
	}

	tracker.Settle(1, 1000)
	if tracked := tracker.Tracked(); tracked != 0 {
		t.Fatalf("expected settled usage to be dropped, %d tokens still held", tracked)
	}
	if _, ok := tracker.Admit(1, 1000, limitOf(2000)); !ok {
		t.Fatal("expected admission once the stored total carried the usage")
	}
}

func TestTrackerIgnoresUnlimitedTokens(t *testing.T) {
	tracker := NewTracker()

	for range 100 {
		reservation, ok := tracker.Admit(1, 1<<40, nil)
		if !ok {
			t.Fatal("a token with no limit must always be admitted")
		}
		reservation.Release()
	}
	if tracked := tracker.Tracked(); tracked != 0 {
		t.Fatalf("a token with no limit has no budget to weigh, %d tokens held", tracked)
	}
}

func TestReservationReleaseIsIdempotent(t *testing.T) {
	tracker := NewTracker()
	limit := limitOf(10 * ProvisionalCost)

	first, _ := tracker.Admit(1, 0, limit)
	second, _ := tracker.Admit(1, 0, limit)

	first.Release()
	first.Release()

	if outstanding := tracker.Outstanding(1); outstanding != ProvisionalCost {
		t.Fatalf("a repeated release must not free another request's hold, outstanding %d", outstanding)
	}
	second.Release()
	if tracked := tracker.Tracked(); tracked != 0 {
		t.Fatalf("expected the token to be dropped once idle, %d tokens held", tracked)
	}
}

func TestTrackerConcurrentAdmission(t *testing.T) {
	tracker := NewTracker()
	limit := limitOf(10 * ProvisionalCost)

	var mu sync.Mutex
	admitted := 0

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if _, ok := tracker.Admit(7, 0, limit); !ok {
				return
			}
			mu.Lock()
			admitted++
			mu.Unlock()
		})
	}
	wg.Wait()

	// 全程没有释放，所以不论 goroutine 怎样交错，上限都是准确的。
	if admitted != 10 {
		t.Fatalf("expected 10 concurrent admissions, got %d", admitted)
	}
}

func TestRetriesAreCoveredByOneReservation(t *testing.T) {
	tracker := NewTracker()

	// 一个会重试的下游请求只预占一次，每次尝试的用量一知道就计入。各次尝试依次
	// 进行，所以暂估用量只代表在途的那次；这里断言已结束的尝试按实际花费占用，
	// 而不是每次各占一份暂估用量。
	reservation, ok := tracker.Admit(1, 0, limitOf(1<<40))
	if !ok {
		t.Fatal("a token with room should be admitted")
	}
	if held := tracker.Outstanding(1); held != ProvisionalCost {
		t.Fatalf("outstanding = %d, want one provisional charge", held)
	}

	tracker.Meter(1, 500) // 失败的那次尝试
	tracker.Meter(1, 800) // 成功的那次尝试
	reservation.Release()

	if held := tracker.Outstanding(1); held != 1300 {
		t.Errorf("outstanding = %d, want the exact 1300 the two attempts used", held)
	}

	tracker.Settle(1, 1300)
	if tracked := tracker.Tracked(); tracked != 0 {
		t.Errorf("%d tokens still held after both rows committed", tracked)
	}
}
