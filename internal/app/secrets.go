package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/liguangsheng/wildtoken/internal/config"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/secret"
)

// setUpSecrets 选定用来加密凭证的密钥，并让数据库与它一致。
//
// 密钥先取 ENCRYPTION_KEY，其次取数据库旁边的密钥文件，都没有就当场新建密钥
// 文件。最后一种只在库里还没有加密内容时才行，因为新密钥打不开旧密钥加密的内容。
func setUpSecrets(ctx context.Context, database *sql.DB, settings config.DatabaseSettings) error {
	keyPath, err := secretKeyPath(settings)
	if err != nil {
		return err
	}

	filePassphrase, fileFound := "", false
	if keyPath != "" {
		if filePassphrase, fileFound, err = secret.ReadKeyFile(keyPath); err != nil {
			return err
		}
	}

	// 和 faketoken 一样去掉首尾空白，同一个配置值才会派生出同一把密钥。
	passphrase := strings.TrimSpace(settings.EncryptionKey)

	var key, previous *secret.Cipher
	var source string
	switch {
	case passphrase != "":
		source = "ENCRYPTION_KEY"
		if len(passphrase) < 32 {
			slog.Warn("ENCRYPTION_KEY is short; generate one with: openssl rand -hex 32")
		}
		if key, err = secret.New(passphrase); err != nil {
			return err
		}
		// 设置 ENCRYPTION_KEY 之前由密钥文件加密的内容，要换到新密钥下。
		if fileFound {
			if previous, err = secret.New(filePassphrase); err != nil {
				return err
			}
		}
	case fileFound:
		source = keyPath
		if key, err = secret.New(filePassphrase); err != nil {
			return err
		}
	default:
		if source, key, err = newSecretKey(ctx, database, keyPath); err != nil {
			return err
		}
	}

	report, err := db.SealSecrets(ctx, database, key, previous)
	if err != nil {
		return fmt.Errorf("seal stored credentials: %w (key from %s)", err, source)
	}
	db.UseSecrets(key)

	slog.Info("credentials sealed at rest", "key", source,
		"sealed", report.Sealed, "resealed", report.Resealed)
	if report.Resealed > 0 {
		slog.Info("credentials moved off the key file; it now only opens older backups", "path", keyPath)
	}
	return nil
}

// newSecretKey 为还没有密钥的数据库生成一把。
func newSecretKey(ctx context.Context, database *sql.DB, keyPath string) (string, *secret.Cipher, error) {
	sealed, err := db.HasSealedSecrets(ctx, database)
	if err != nil {
		return "", nil, fmt.Errorf("read stored credentials: %w", err)
	}
	if sealed {
		return "", nil, fmt.Errorf("stored credentials are sealed, "+
			"but neither ENCRYPTION_KEY nor the key file %s is there to open them", keyPath)
	}

	source := keyPath + " (new)"
	var passphrase string
	if keyPath == "" {
		// 内存数据库随进程消失，它的密钥也一样。
		source = "an in-memory key"
		passphrase, err = secret.GenerateKey()
	} else {
		passphrase, err = secret.CreateKeyFile(keyPath)
	}
	if err != nil {
		return "", nil, err
	}

	key, err := secret.New(passphrase)
	return source, key, err
}

// databaseFile 返回数据库在磁盘上的路径，内存数据库返回 ""。
func databaseFile(settings config.DatabaseSettings) (string, error) {
	dsn, err := sqliteDSN(settings)
	if err != nil {
		return "", err
	}

	path, _, _ := strings.Cut(dsn, "?")
	path = strings.TrimPrefix(strings.TrimPrefix(path, "file:"), "//")
	if path == "" || strings.HasPrefix(path, ":memory:") {
		return "", nil
	}
	return path, nil
}

// secretKeyPath 给出数据库旁边的密钥文件："/data/wildtoken.db" 的密钥放在
// "/data/wildtoken.key"。内存数据库没有密钥文件。
func secretKeyPath(settings config.DatabaseSettings) (string, error) {
	path, err := databaseFile(settings)
	if err != nil || path == "" {
		return "", err
	}

	keyPath := strings.TrimSuffix(path, filepath.Ext(path)) + ".key"
	if keyPath == path {
		// 数据库名就是 x.key 时，密钥存到 x.key.key，不能存进数据库自己。
		keyPath += ".key"
	}
	return keyPath, nil
}
