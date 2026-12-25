package db

import (
	"encoding/json"
	"strings"

	"github.com/liguangsheng/wildtoken/internal/secret"
)

// 只要含有静态凭证，整个 map 就一起加密。占位符里没有凭证；损坏的 JSON 照原样
// 留着，供控制台排查。
func hasHeaderSecrets(stored string) bool {
	var headers map[string]string
	if json.Unmarshal([]byte(stored), &headers) != nil {
		return false
	}
	for name, value := range headers {
		if secret.IsSensitiveHeaderName(name) && value != "" &&
			!strings.HasPrefix(value, "{client_header:") {
			return true
		}
	}
	return false
}
