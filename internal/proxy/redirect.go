package proxy

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/liguangsheng/wildtoken/internal/models"
)

type relayRootKey struct{}

func markRelayRequest(request *http.Request, path string) *http.Request {
	root := strings.TrimSuffix(request.URL.Path, path)
	return request.WithContext(context.WithValue(request.Context(), relayRootKey{}, root))
}

// ValidateRelayRedirect 保证中转的请求重定向后仍在端点白名单内。控制台的探测
// 请求不带中转根路径，沿用自己的 URL 规则。
func ValidateRelayRedirect(request, original *http.Request) error {
	root, relay := original.Context().Value(relayRootKey{}).(string)
	if !relay {
		return nil
	}
	path, underRoot := strings.CutPrefix(request.URL.Path, root)
	if !underRoot || !models.ProxyEndpointAllowed(request.Method, path) {
		return fmt.Errorf("upstream redirected outside the allowed endpoints")
	}
	return nil
}
