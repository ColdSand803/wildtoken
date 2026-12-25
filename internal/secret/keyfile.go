package secret

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// GenerateKey 返回一个新口令：32 个随机字节的十六进制，也就是
// `openssl rand -hex 32` 输出、ENCRYPTION_KEY 接受的形式。
func GenerateKey() (string, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// ReadKeyFile 返回 path 处保存的口令，文件不存在时 ok 为 false。属组和其他
// 用户的访问权限会去掉，和数据库文件一样。
func ReadKeyFile(path string) (passphrase string, ok bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read key file: %w", err)
	}

	passphrase = strings.TrimSpace(string(data))
	if passphrase == "" {
		// 这和文件缺失不同：换掉它，用它加密过的内容就再也解不开。
		return "", false, fmt.Errorf("key file %s is empty", path)
	}

	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, info.Mode().Perm()&0o700); err != nil {
			slog.Warn("could not restrict key file permissions", "path", path, "error", err)
		}
	}
	return passphrase, true, nil
}

// CreateKeyFile 生成一个新口令写到 path，只有属主可读，绝不替换已有的文件。
func CreateKeyFile(path string) (string, error) {
	passphrase, err := GenerateKey()
	if err != nil {
		return "", err
	}

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create key file: %w", err)
	}

	// 先落盘，再用它加密任何东西：密钥若因崩溃丢失，所有凭证都会跟着报废。
	_, err = file.WriteString(passphrase + "\n")
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
		return "", fmt.Errorf("write key file: %w", err)
	}

	// 目录项也要落盘。尽力而为：Windows 无法同步目录。
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		dir.Sync()
		dir.Close()
	}
	return passphrase, nil
}
