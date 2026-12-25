package models

import "strings"

// ValidResponseID 只接受单个不透明的路径段。
func ValidResponseID(id string) bool {
	return id != "" && len(id) <= 512 && id != "." && id != ".." &&
		!strings.ContainsAny(id, "/\\%?#") && !strings.ContainsFunc(id, func(r rune) bool {
		return r <= ' ' || r == 127
	})
}

// ResponseRoute 把提供商侧的状态绑定到创建它的令牌和账号。
type ResponseRoute struct {
	ResponseID       string
	TokenID          int64
	UpstreamID       int64
	KeyID            int64
	CredentialDigest string
	RequestModel     string
}
