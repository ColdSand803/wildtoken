package authstate

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/argon2"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// Argon2id 参数，取本服务早先所用 Rust `argon2` crate 的默认值。没有配套迁移就不能
// 改：哈希里记着自己的参数，已存凭证照样能校验，但新哈希的计算开销应与旧的相当。
const (
	argonMemoryKiB uint32 = 19456
	argonTime      uint32 = 2
	argonThreads   uint8  = 1
	argonKeyLen    uint32 = 32
	argonSaltLen          = 16
	argonVersion          = argon2.Version // 0x13，即 PHC 字符串里的 `v=19`
	// argonMinMemoryKiB 和 argonMaxMemoryKiB 限定存储的哈希可以要求多少内存。
	// 下限是 argon2 在本服务所用并行度下的最小值；上限防止损坏的行要求一块机器
	// 给不出的内存。
	argonMinMemoryKiB uint32 = 8
	argonMaxMemoryKiB uint32 = 1 << 21 // 2 GiB
)

// phcEncoding 是 PHC 字符串所用的标准 base64，不带填充。
var phcEncoding = base64.StdEncoding.WithPadding(base64.NoPadding)

var errMalformedHash = errors.New("malformed Argon2 PHC string")

// HashAdminToken 生成 PHC 格式的 Argon2id 哈希。明文从不落盘。
func HashAdminToken(token string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("could not hash admin credential: %w", err)
	}
	key := argon2.IDKey([]byte(token), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argonVersion, argonMemoryKiB, argonTime, argonThreads,
		phcEncoding.EncodeToString(salt), phcEncoding.EncodeToString(key)), nil
}

// VerifyAdminToken 用存储的凭证快照校验令牌。
//
// 参数取自存储的字符串，不用上面的常量，所以旧版本用其他参数写下的哈希仍能通过校验。
func VerifyAdminToken(credential models.AdminCredential, token string) bool {
	memory, time, threads, salt, expected, err := parsePHC(credential.CredentialHash)
	if err != nil {
		return false
	}
	derived := argon2.IDKey([]byte(token), salt, time, memory, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

// parsePHC 解析 `$argon2id$v=19$m=...,t=...,p=...$salt$hash`。
func parsePHC(encoded string) (memory, time uint32, threads uint8, salt, hash []byte, err error) {
	fields := strings.Split(encoded, "$")
	// 格式正确的字符串以 '$' 开头，所以切开后第一段是空的。
	if len(fields) != 6 || fields[0] != "" || fields[1] != "argon2id" {
		return 0, 0, 0, nil, nil, errMalformedHash
	}

	var version int
	if _, err := fmt.Sscanf(fields[2], "v=%d", &version); err != nil {
		return 0, 0, 0, nil, nil, errMalformedHash
	}
	if version != argonVersion {
		return 0, 0, 0, nil, nil, fmt.Errorf("%w: unsupported version %d", errMalformedHash, version)
	}

	var parsedThreads uint8
	if _, err := fmt.Sscanf(fields[3], "m=%d,t=%d,p=%d", &memory, &time, &parsedThreads); err != nil {
		return 0, 0, 0, nil, nil, errMalformedHash
	}
	// time 或线程数为 0 时 argon2.IDKey 会 panic，memory 则是一上来就按 KiB 数
	// 分配，所以 t=0 或 m=4294967295 的行会让整个进程崩溃。有一处调用发生在服务
	// 开始监听之前，到 main 之间没有 recover；一旦出事，每次启动都会从加密包里
	// 抛出 panic，没有任何信息指向凭证那一行。
	if time < 1 || parsedThreads < 1 || memory < argonMinMemoryKiB || memory > argonMaxMemoryKiB {
		return 0, 0, 0, nil, nil, errMalformedHash
	}

	if salt, err = phcEncoding.DecodeString(fields[4]); err != nil {
		return 0, 0, 0, nil, nil, errMalformedHash
	}
	if hash, err = phcEncoding.DecodeString(fields[5]); err != nil {
		return 0, 0, 0, nil, nil, errMalformedHash
	}
	if len(salt) == 0 || len(hash) == 0 {
		return 0, 0, 0, nil, nil, errMalformedHash
	}
	return memory, time, parsedThreads, salt, hash, nil
}

// cachedToken 把令牌指纹和它通过校验时的凭证版本记在一起，过时的凭证就不会从
// 缓存放行。
type cachedToken struct {
	credentialVersion int64
	fingerprint       [32]byte
}

// authCache 记住已经通过真正校验的令牌。
type authCache struct {
	key [32]byte
	// mu 只保护一次比较。要是整个 Argon2id 校验期间都占着它，未认证的调用方就能
	// 卡住已认证的。
	mu       sync.Mutex
	verified *cachedToken
	queue    *verificationQueue

	// argon2Verifications 统计真正校验了多少次，供测试断言缓存确实挡住了重复请求。
	argon2Verifications atomic.Uint64
}

func newAuthCache() (*authCache, error) {
	cache := &authCache{queue: newVerificationQueue()}
	if _, err := rand.Read(cache.key[:]); err != nil {
		return nil, fmt.Errorf("could not seed the admin authentication cache: %w", err)
	}
	return cache, nil
}

func (c *authCache) fingerprint(token string) [32]byte {
	mac := hmac.New(sha256.New, c.key[:])
	mac.Write([]byte(token))
	return [32]byte(mac.Sum(nil))
}

func (c *authCache) hit(fingerprint [32]byte, credentialVersion int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.verified == nil || c.verified.credentialVersion != credentialVersion {
		return false
	}
	return subtle.ConstantTimeCompare(c.verified.fingerprint[:], fingerprint[:]) == 1
}

func (c *authCache) store(fingerprint [32]byte, credentialVersion int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verified = &cachedToken{credentialVersion: credentialVersion, fingerprint: fingerprint}
}

func (c *authCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verified = nil
}

// Credentials 对照当前凭证认证管理员令牌。
type Credentials struct {
	mu      sync.RWMutex
	current models.AdminCredential
	// version 是已提交凭证的版本号，发布新快照之前先推进它，新到的请求就遇不到
	// 「已提交、未发布」的空档。
	version  atomic.Int64
	cache    *authCache
	throttle *Throttle
}

// NewCredentials 发布一份已提交的凭证快照。
func NewCredentials(credential models.AdminCredential, throttle *Throttle) (*Credentials, error) {
	cache, err := newAuthCache()
	if err != nil {
		return nil, err
	}
	credentials := &Credentials{current: credential, cache: cache, throttle: throttle}
	credentials.version.Store(credential.CredentialVersion)
	return credentials, nil
}

// Snapshot 返回当前凭证。
func (c *Credentials) Snapshot() models.AdminCredential {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.current
}

// Version 返回当前已提交凭证的版本号。
func (c *Credentials) Version() int64 { return c.version.Load() }

// Authenticate 返回令牌通过校验时的凭证版本。
func (c *Credentials) Authenticate(token string, client Client) (int64, bool) {
	fingerprint := c.cache.fingerprint(token)

	// 已经校验过的令牌直接应答，不占校验槽位，错误令牌的请求就不会排到已登录的
	// 管理员前面。凭证轮换时会清空缓存，每条缓存又记着通过校验时的凭证版本，
	// 所以过时的凭证不会在这里放行。
	credentialVersion := c.version.Load()
	if c.cache.hit(fingerprint, credentialVersion) {
		return credentialVersion, true
	}

	if !c.throttle.Admit(client) {
		return 0, false
	}
	release, admitted := c.cache.queue.enter()
	if !admitted {
		return 0, false
	}
	defer release()

	// 刚才占着槽位的请求，校验的可能就是同一个令牌。
	credentialVersion = c.version.Load()
	if c.cache.hit(fingerprint, credentialVersion) {
		return credentialVersion, true
	}

	credential := c.Snapshot()
	if credential.CredentialVersion != credentialVersion {
		return 0, false
	}

	c.cache.argon2Verifications.Add(1)
	if !VerifyAdminToken(credential, token) {
		c.throttle.RecordFailure(client)
		return 0, false
	}
	// 校验途中凭证轮换了，这不算调用方的失败，代价只是这一次请求。
	if c.version.Load() != credentialVersion {
		return 0, false
	}

	c.cache.store(fingerprint, credentialVersion)
	c.throttle.RecordSuccess(client)
	return credentialVersion, true
}

// Publish 换上已提交到 SQLite 的凭证。
//
// 版本号是原子变量，用来堵住认证在「已提交、未发布」之间的空档。它只增不减，
// 这个信号就不会回退；几次轮换的数据库操作可能不按顺序完成，锁保证凭证快照本身
// 也只会变新。
func (c *Credentials) Publish(credential models.AdminCredential) {
	for {
		current := c.version.Load()
		if credential.CredentialVersion <= current {
			break
		}
		if c.version.CompareAndSwap(current, credential.CredentialVersion) {
			break
		}
	}

	c.mu.Lock()
	if credential.CredentialVersion > c.current.CredentialVersion {
		c.current = credential
	}
	c.mu.Unlock()

	c.cache.clear()
}
