package authstate

import (
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// 这组样本由 Rust 的 `argon2` crate v0.5.3 用 `Argon2::default()` 生成，和旧
// 实现的配置完全一样。要证明从 Rust 版升级上来的管理员用原有数据库仍能登录，
// 靠的就是它们。
const (
	rustHashStrongToken = "$argon2id$v=19$m=19456,t=2,p=1$MWM39sxqr7JgfYYAAWFYHg$csDRV3g35qzySidcgTxSmpnUQKnYE0dOk2yBpQ53030"
	rustStrongToken     = "strong-admin-token-for-tests"

	rustHashChangeMe = "$argon2id$v=19$m=19456,t=2,p=1$qlgYnFza3O2mZ3sEFaoEVQ$DHJbHg0hfLKVpUjNeOT0wSr5Qrv48Ets9aWf5ONeWME"
	rustChangeMe     = "change-me"
)

func TestVerifiesHashesProducedByTheRustImplementation(t *testing.T) {
	for _, fixture := range []struct{ hash, token string }{
		{rustHashStrongToken, rustStrongToken},
		{rustHashChangeMe, rustChangeMe},
	} {
		credential := models.AdminCredential{CredentialHash: fixture.hash, CredentialVersion: 1}
		if !VerifyAdminToken(credential, fixture.token) {
			t.Errorf("a Rust-produced hash did not verify for %q", fixture.token)
		}
		if VerifyAdminToken(credential, fixture.token+"x") {
			t.Errorf("a wrong token verified against the hash for %q", fixture.token)
		}
	}

	// 两个样本不能用对方的令牌通过校验。
	crossed := models.AdminCredential{CredentialHash: rustHashStrongToken, CredentialVersion: 1}
	if VerifyAdminToken(crossed, rustChangeMe) {
		t.Error("a hash verified against an unrelated token")
	}
}

func TestOurOwnHashesUseTheSameParametersAndRoundTrip(t *testing.T) {
	hash, err := HashAdminToken(rustStrongToken)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}

	memory, timeCost, threads, salt, key, err := parsePHC(hash)
	if err != nil {
		t.Fatalf("parse our own hash: %v", err)
	}
	if memory != argonMemoryKiB || timeCost != argonTime || threads != argonThreads {
		t.Errorf("parameters m=%d,t=%d,p=%d, want m=%d,t=%d,p=%d",
			memory, timeCost, threads, argonMemoryKiB, argonTime, argonThreads)
	}
	if len(salt) != argonSaltLen || len(key) != int(argonKeyLen) {
		t.Errorf("salt=%d bytes key=%d bytes, want %d and %d",
			len(salt), len(key), argonSaltLen, argonKeyLen)
	}

	// 我们的参数和 Rust 的默认值一致，所以样本解析出的参数应当相同。
	rustMemory, rustTime, rustThreads, _, _, err := parsePHC(rustHashStrongToken)
	if err != nil {
		t.Fatalf("parse the Rust fixture: %v", err)
	}
	if rustMemory != memory || rustTime != timeCost || rustThreads != threads {
		t.Errorf("our parameters drifted from the Rust defaults: got m=%d,t=%d,p=%d want m=%d,t=%d,p=%d",
			memory, timeCost, threads, rustMemory, rustTime, rustThreads)
	}

	credential := models.AdminCredential{CredentialHash: hash, CredentialVersion: 1}
	if !VerifyAdminToken(credential, rustStrongToken) {
		t.Error("our own hash did not verify")
	}

	// 盐是随机的，同一个令牌再算一次，哈希应当不同。
	other, err := HashAdminToken(rustStrongToken)
	if err != nil {
		t.Fatalf("second hash: %v", err)
	}
	if other == hash {
		t.Error("two hashes of the same token were identical; the salt is not random")
	}
}

func TestMalformedHashesAreRejectedRatherThanPanicking(t *testing.T) {
	for _, encoded := range []string{
		"",
		"not-a-phc-string",
		"$argon2id$v=19$m=19456,t=2,p=1$onlyfourfields",
		// 别的算法不能当成 argon2id 悄悄放过。
		"$argon2i$v=19$m=19456,t=2,p=1$MWM39sxqr7JgfYYAAWFYHg$csDRV3g35qzySidcgTxSmpnUQKnYE0dOk2yBpQ53030",
		// 不支持的版本。
		"$argon2id$v=16$m=19456,t=2,p=1$MWM39sxqr7JgfYYAAWFYHg$csDRV3g35qzySidcgTxSmpnUQKnYE0dOk2yBpQ53030",
		// 盐不是合法的 base64。
		"$argon2id$v=19$m=19456,t=2,p=1$!!!!$csDRV3g35qzySidcgTxSmpnUQKnYE0dOk2yBpQ53030",
		// 哈希段为空。
		"$argon2id$v=19$m=19456,t=2,p=1$MWM39sxqr7JgfYYAAWFYHg$",
	} {
		credential := models.AdminCredential{CredentialHash: encoded, CredentialVersion: 1}
		if VerifyAdminToken(credential, rustStrongToken) {
			t.Errorf("malformed hash %q was accepted", encoded)
		}
	}
}

func remoteClient(t *testing.T, address string) Client {
	t.Helper()
	addr, err := netip.ParseAddr(address)
	if err != nil {
		t.Fatalf("parse %s: %v", address, err)
	}
	return ClientFromAddr(addr)
}

func TestFreeAttemptsAreUnpenalizedThenBackoffDoublesToACap(t *testing.T) {
	for failures := uint32(0); failures <= freeAttempts; failures++ {
		if _, penalized := backoff(failures); penalized {
			t.Errorf("failure #%d was penalized within the free attempts", failures)
		}
	}
	for _, testCase := range []struct {
		failures uint32
		want     time.Duration
	}{
		{freeAttempts + 1, baseBackoff},
		{freeAttempts + 2, baseBackoff * 2},
		{freeAttempts + 3, baseBackoff * 4},
		{^uint32(0), maxBackoff},
	} {
		delay, penalized := backoff(testCase.failures)
		if !penalized || delay != testCase.want {
			t.Errorf("backoff(%d) = %v (penalized=%v), want %v",
				testCase.failures, delay, penalized, testCase.want)
		}
	}
}

func TestLoopbackKeepsItsFreeAttemptsButNotAFreePass(t *testing.T) {
	throttle := NewThrottle()
	loopback := Client{Kind: ClientLoopback}

	// 管理员输错令牌不受罚：本机没有可跟踪的地址，也就没有按客户端计的退避。
	for range freeAttempts {
		throttle.RecordFailure(loopback)
		if !throttle.Admit(loopback) {
			t.Fatal("a loopback caller was blocked within its free attempts")
		}
	}

	// 大量失败就是另一回事了。网关前面有同机反向代理时，全世界的调用方都以本机
	// 身份到达；原先本机不受闸门约束，拦着猜令牌的就只剩 Argon2id 自身的开销。
	for range globalThreshold {
		throttle.RecordFailure(loopback)
	}
	if throttle.Admit(loopback) {
		t.Error("the gate did not refuse a loopback caller after a flood of failures")
	}
}

func TestARemoteFloodCannotLockOutTheLocalOperator(t *testing.T) {
	throttle := NewThrottle()
	noisy := remoteClient(t, "203.0.113.9")

	for range globalThreshold {
		throttle.RecordFailure(noisy)
	}

	// 两道闸门分开计数，为的就是这个：控制台遭到攻击时，从它所在的机器上必须还
	// 能进得去。
	if !throttle.Admit(Client{Kind: ClientLoopback}) {
		t.Error("a remote flood locked the local operator out")
	}
}

func TestAClientIsBlockedOnlyAfterItsFreeAttempts(t *testing.T) {
	throttle := NewThrottle()
	client := remoteClient(t, "203.0.113.7")

	for range freeAttempts {
		if !throttle.Admit(client) {
			t.Fatal("a client was blocked within its free attempts")
		}
		throttle.RecordFailure(client)
	}
	if !throttle.Admit(client) {
		t.Fatal("the last free attempt was refused")
	}
	throttle.RecordFailure(client)
	if throttle.Admit(client) {
		t.Error("the client was admitted past its free attempts")
	}
}

func TestSuccessClearsTheFailureStreak(t *testing.T) {
	throttle := NewThrottle()
	client := remoteClient(t, "203.0.113.8")

	for range freeAttempts + 1 {
		throttle.RecordFailure(client)
	}
	if throttle.Admit(client) {
		t.Fatal("the client was not blocked after exhausting its free attempts")
	}

	throttle.RecordSuccess(client)
	if !throttle.Admit(client) {
		t.Error("a valid token did not buy the client back in")
	}
}

func TestOneClientCannotBlockAnotherUntilTheGlobalGateTrips(t *testing.T) {
	throttle := NewThrottle()
	noisy := remoteClient(t, "203.0.113.9")
	quiet := remoteClient(t, "198.51.100.4")

	for range freeAttempts + 1 {
		throttle.RecordFailure(noisy)
	}
	if throttle.Admit(noisy) {
		t.Fatal("the noisy client was not blocked")
	}
	if !throttle.Admit(quiet) {
		t.Fatal("a quiet client was blocked by its peer's failures")
	}

	for range globalThreshold {
		throttle.RecordFailure(noisy)
	}
	if throttle.Admit(quiet) {
		t.Error("the global gate did not refuse a quiet remote caller")
	}
	if !throttle.Admit(Client{Kind: ClientLoopback}) {
		t.Error("the global gate locked out the local operator")
	}
}

func TestRotatingAddressesCannotGrowTheClientMapWithoutEnd(t *testing.T) {
	throttle := NewThrottle()
	for index := range maxTrackedClients + 64 {
		addr := netip.AddrFrom16([16]byte{
			byte(index >> 24), byte(index >> 16), byte(index >> 8), byte(index),
			0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1,
		})
		throttle.RecordFailure(ClientFromAddr(addr))
	}
	if tracked := throttle.trackedClients(); tracked > maxTrackedClients {
		t.Errorf("tracked %d clients, want at most %d", tracked, maxTrackedClients)
	}
}

func TestTheVerificationQueueRefusesSurplusWaiters(t *testing.T) {
	queue := newVerificationQueue()
	release, admitted := queue.enter()
	if !admitted {
		t.Fatal("the first caller did not take the slot")
	}

	var waiters sync.WaitGroup
	results := make([]bool, maxVerificationWaiters)
	for i := range maxVerificationWaiters {
		waiters.Add(1)
		go func() {
			defer waiters.Done()
			waiterRelease, ok := queue.enter()
			results[i] = ok
			if ok {
				waiterRelease()
			}
		}()
	}

	// 等所有 goroutine 都排进队列，再测溢出。
	deadline := time.Now().Add(5 * time.Second)
	for queue.waitingCount() < maxVerificationWaiters {
		if time.Now().After(deadline) {
			t.Fatal("the waiters never filled the queue")
		}
		time.Sleep(time.Millisecond)
	}

	if _, ok := queue.enter(); ok {
		t.Error("a surplus waiter was admitted")
	}

	release()
	waiters.Wait()
	for i, ok := range results {
		if !ok {
			t.Errorf("queued waiter %d was refused", i)
		}
	}

	finalRelease, ok := queue.enter()
	if !ok {
		t.Fatal("the slot was not released")
	}
	finalRelease()
}

func TestAuthenticationCachesAVerifiedTokenAndInvalidatesOnRotation(t *testing.T) {
	hash, err := HashAdminToken(rustStrongToken)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	throttle := NewThrottle()
	credentials, err := NewCredentials(
		models.AdminCredential{CredentialHash: hash, CredentialVersion: 1}, throttle)
	if err != nil {
		t.Fatalf("new credentials: %v", err)
	}
	client := Client{Kind: ClientLoopback}

	version, ok := credentials.Authenticate(rustStrongToken, client)
	if !ok || version != 1 {
		t.Fatalf("first authentication = (%d, %v), want (1, true)", version, ok)
	}
	if verifications := credentials.cache.argon2Verifications.Load(); verifications != 1 {
		t.Fatalf("first authentication ran %d verifications, want 1", verifications)
	}

	// 重复的请求由缓存应答，不再付出 Argon2id 的开销。
	for range 10 {
		if _, ok := credentials.Authenticate(rustStrongToken, client); !ok {
			t.Fatal("a cached token was refused")
		}
	}
	if verifications := credentials.cache.argon2Verifications.Load(); verifications != 1 {
		t.Errorf("cached authentications ran %d verifications, want 1", verifications)
	}

	// 轮换凭证会清空缓存，旧令牌立即失效。
	rotatedHash, err := HashAdminToken("a-different-admin-token-value")
	if err != nil {
		t.Fatalf("rotate hash: %v", err)
	}
	credentials.Publish(models.AdminCredential{CredentialHash: rotatedHash, CredentialVersion: 2})

	if _, ok := credentials.Authenticate(rustStrongToken, client); ok {
		t.Error("the pre-rotation token still authenticated")
	}
	if version, ok := credentials.Authenticate("a-different-admin-token-value", client); !ok || version != 2 {
		t.Errorf("post-rotation authentication = (%d, %v), want (2, true)", version, ok)
	}
}

func TestPublishIgnoresAnOlderCredentialSnapshot(t *testing.T) {
	hash, err := HashAdminToken(rustStrongToken)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	credentials, err := NewCredentials(
		models.AdminCredential{CredentialHash: hash, CredentialVersion: 5}, NewThrottle())
	if err != nil {
		t.Fatalf("new credentials: %v", err)
	}

	credentials.Publish(models.AdminCredential{CredentialHash: "stale", CredentialVersion: 3})
	if version := credentials.Version(); version != 5 {
		t.Errorf("version = %d, want the generation to never move backwards", version)
	}
	if snapshot := credentials.Snapshot(); snapshot.CredentialHash != hash {
		t.Error("an older snapshot overwrote the current credential")
	}
}

func TestThrottledClientsNeverReachVerification(t *testing.T) {
	hash, err := HashAdminToken(rustStrongToken)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	throttle := NewThrottle()
	credentials, err := NewCredentials(
		models.AdminCredential{CredentialHash: hash, CredentialVersion: 1}, throttle)
	if err != nil {
		t.Fatalf("new credentials: %v", err)
	}
	client := remoteClient(t, "203.0.113.20")

	for range freeAttempts + 1 {
		if _, ok := credentials.Authenticate("wrong-token", client); ok {
			t.Fatal("a wrong token authenticated")
		}
	}
	blockedAt := credentials.cache.argon2Verifications.Load()

	// 进入退避后继续尝试，不能再触发 Argon2id 校验。
	for range 5 {
		if _, ok := credentials.Authenticate("wrong-token", client); ok {
			t.Fatal("a blocked client authenticated")
		}
	}
	if after := credentials.cache.argon2Verifications.Load(); after != blockedAt {
		t.Errorf("a blocked client paid for %d verifications", after-blockedAt)
	}

	// 退避期内，正确的令牌也要拒绝。
	if _, ok := credentials.Authenticate(rustStrongToken, client); ok {
		t.Error("a blocked client bypassed the backoff with a valid token")
	}
}

// 距上次失败满 clientResetAfter，这轮连续失败就算结束。原先要等 map 满了去清理
// 时才会忘掉它，客户端几天前的失败还会算进来。
func TestAQuietFailureStreakIsForgotten(t *testing.T) {
	throttle := NewThrottle()
	now := time.Now()
	throttle.now = func() time.Time { return now }
	client := Client{Kind: ClientRemote, Addr: netip.MustParseAddr("203.0.113.9")}

	for range freeAttempts {
		throttle.RecordFailure(client)
	}
	now = now.Add(clientResetAfter)
	throttle.RecordFailure(client)
	if !throttle.Admit(client) {
		t.Error("one failure after a quiet period was penalised for the streak before it")
	}
}
