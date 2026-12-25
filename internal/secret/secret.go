// Package secret 负责加密存储凭证：渠道的 API Key、供控制台复制的令牌明文，以及
// 渠道额外请求头里的敏感值。
//
// 方案沿用 faketoken 的，它加密的值补上前缀就能在这里解开：AES-256-GCM，密钥为
// sha256(passphrase)，没有附加数据，存成 base64(nonce ‖ ciphertext)。
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// prefix 标记已加密的值，借此与加密功能出现之前存下的明文区分；那些明文在启动时
// 就地加密。
const prefix = "enc:v1:"

// ErrWrongKey 表示加密值不是用这把密钥加密的，或者后来损坏了。
var ErrWrongKey = errors.New("sealed value does not open with this key")

// Cipher 用同一把密钥加密和解密。
type Cipher struct {
	aead cipher.AEAD
}

// New 由口令派生密钥。口令是 ENCRYPTION_KEY 的值，或密钥文件的内容，按原样使用。
func New(passphrase string) (*Cipher, error) {
	if passphrase == "" {
		return nil, errors.New("empty passphrase")
	}

	key := sha256.Sum256([]byte(passphrase))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

// Seal 每次用新的 nonce 加密一个值："sk-abc" 变成 "enc:v1:…"，每次得到的字符串
// 都不同。空值仍为空，里面没有要保护的东西。
func (c *Cipher) Seal(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}

	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plain), nil)
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Open 解密 Seal 产生的值。
func (c *Cipher) Open(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}

	encoded, ok := strings.CutPrefix(stored, prefix)
	if !ok {
		return "", errors.New("value is not sealed")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) < c.aead.NonceSize() {
		return "", ErrWrongKey
	}

	nonce, body := raw[:c.aead.NonceSize()], raw[c.aead.NonceSize():]
	plain, err := c.aead.Open(nil, nonce, body, nil)
	if err != nil {
		return "", ErrWrongKey
	}
	return string(plain), nil
}

// IsSealed 判断存下的值是否由 Seal 产生。
func IsSealed(stored string) bool {
	return strings.HasPrefix(stored, prefix)
}
