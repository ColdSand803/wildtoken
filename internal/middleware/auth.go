// Package middleware 认证管理端和下游 API 的调用方。
package middleware

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/authstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/quota"
	"github.com/liguangsheng/wildtoken/internal/ratelimit"
)

type contextKey int

const (
	adminAuthKey contextKey = iota
	downstreamAuthKey
)

// AdminAuth 记录请求认证时所对照的凭证快照。
type AdminAuth struct {
	// CredentialVersion 是本次请求通过校验时的凭证版本。修改凭证的处理函数用它
	// 作 CAS 的前置条件。
	CredentialVersion int64
}

// AdminAuthFrom 返回已授权请求上附带的管理员认证信息。
func AdminAuthFrom(ctx context.Context) (AdminAuth, bool) {
	auth, ok := ctx.Value(adminAuthKey).(AdminAuth)
	return auth, ok
}

// DownstreamAuth 标识代理请求出示的是哪个 API 令牌。
type DownstreamAuth struct {
	TokenID    int64
	TokenName  string
	ClientType string
	// DeclaredClient 是 X-Real-Client 里报的客户端名；调用方没报时为 ""。
	// ClientType 仍从上游看得到的请求头判断。
	DeclaredClient string
	// GroupID 限定这个令牌能到达哪些渠道。
	GroupID int64
	// UsedTokens 和 LimitTokens 是放行本次请求时的额度状态。令牌不限额度时
	// LimitTokens 为 nil。
	UsedTokens  int64
	LimitTokens *int64
	// AllowedModels 限定能请求哪些模型；空表示不限。
	AllowedModels []string
}

// DownstreamAuthFrom 返回已授权请求上附带的下游认证信息。
func DownstreamAuthFrom(ctx context.Context) (DownstreamAuth, bool) {
	auth, ok := ctx.Value(downstreamAuthKey).(DownstreamAuth)
	return auth, ok
}

// RequireAdmin 对照当前的 Argon2id 凭证快照校验 `x-admin-token` 头。所有认证
// 失败在调用方看来都一样，这是有意为之。
//
// clientIPHeader 是可以信任的转发头名称；服务前面没有代理时为空。
func RequireAdmin(credentials *authstate.Credentials, clientIPHeader string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get("x-admin-token")
			if token == "" {
				writeUnauthorized(w)
				return
			}

			client := adminClient(r, clientIPHeader)
			credentialVersion, ok := credentials.Authenticate(token, client)
			if !ok {
				writeUnauthorized(w)
				return
			}

			ctx := context.WithValue(r.Context(), adminAuthKey,
				AdminAuth{CredentialVersion: credentialVersion})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeUnauthorized(w http.ResponseWriter) {
	apperr.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}

// adminClient 识别调用方，供认证节流使用。
//
// 管理员指定了转发头，而且连接来自代理可能在的地方，才会读这个头：反向代理经
// 本机或内网连到网关。要是谁带来的头都认，能直连端口的调用方每次请求编一个新
// 地址，就永远攒不出足以拦下它的连续失败。
//
// 这样得到的地址一律算远程，否则谁都可以自称 127.0.0.1，把失败记到管理员自己的
// 闸门上。
func adminClient(r *http.Request, clientIPHeader string) authstate.Client {
	peer := peerAddr(r)

	if clientIPHeader != "" && couldBeProxy(peer) {
		forwarded := r.Header.Get(clientIPHeader)
		if forwarded != "" {
			// 最后一段才是代理自己写的。像 nginx 的 $proxy_add_x_forwarded_for
			// 这种追加式的代理，第一段由调用方说了算；取第一段的话，它每次尝试
			// 都能报一个新地址，永远拦不住。
			last := forwarded[strings.LastIndex(forwarded, ",")+1:]
			if addr, ok := parseForwardedAddr(last); ok {
				return authstate.Client{Kind: authstate.ClientRemote, Addr: addr}
			}
		}
	}

	if !peer.IsValid() {
		return authstate.UnknownClient()
	}
	return authstate.ClientFromAddr(peer)
}

// peerAddr 是发起连接的那台机器的地址，请求里只有这一项由不得调用方挑。
func peerAddr(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// carrierGradeNAT 是 100.64.0.0/10。Addr.IsPrivate 不包括它，但 Tailscale
// 之类的组网 VPN 就把节点放在这里。反向代理放在这个网段是真实的部署方式，不理会
// 它的转发头，所有管理员就会挤在同一条节流记录上。
var carrierGradeNAT = netip.MustParsePrefix("100.64.0.0/10")

// couldBeProxy 判断一条连接像不像来自管理员自己的反向代理，而不是直接来自公网。
//
// 代理在公网地址上时，光凭连接认不出来，所以不理会它的转发头，它后面的调用方都
// 按代理自己的地址跟踪。这样偏向安全：伪造的头甩不掉连续失败；但要把代理放到
// 公网地址之前，应当知道这一点。
func couldBeProxy(addr netip.Addr) bool {
	return addr.IsValid() &&
		(addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
			carrierGradeNAT.Contains(addr))
}

// parseForwardedAddr 接受裸地址，以及代理有时会写出的 `host:port` 和
// `[v6]:port` 形式。
func parseForwardedAddr(value string) (netip.Addr, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(value); err == nil {
		return addr.Unmap(), true
	}
	if addrPort, err := netip.ParseAddrPort(value); err == nil {
		return addrPort.Addr().Unmap(), true
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		if addr, err := netip.ParseAddr(host); err == nil {
			return addr.Unmap(), true
		}
	}
	// 带方括号却没有端口的地址，上面几种解析都不认。
	if trimmed := strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"); trimmed != value {
		if addr, err := netip.ParseAddr(trimmed); err == nil {
			return addr.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

// RequireDownstream 对照 api_tokens 表校验调用方的 API 令牌，只接受已启用且未
// 过期的行。
func RequireDownstream(database *sql.DB, limiter *ratelimit.Limiter,
	quotas *quota.Tracker) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Anthropic 客户端用 x-api-key 认证，也要求用自己的错误格式。这里的
			// 判断方式和处理函数、构造请求头的代码一致。原先比较的是原始路径，
			// /v1//messages 在这里按 OpenAI 认证，转发时却按 Anthropic；用
			// x-api-key 的调用方因此遭到拒绝，而这条路由本来接受它。
			anthropic := models.IsAnthropicMessages(models.ProxyPath(r.URL.Path))

			token, ok := extractDownstreamToken(r, anthropic)
			if !ok {
				writeDownstreamRejection(w, anthropic, http.StatusUnauthorized,
					"Incorrect API key provided")
				return
			}

			credential, found, err := LookupEnabledDownstreamToken(r.Context(), database, token)
			if err != nil {
				writeDownstreamRejection(w, anthropic, http.StatusInternalServerError,
					"database error")
				return
			}
			if !found {
				writeDownstreamRejection(w, anthropic, http.StatusUnauthorized,
					"Incorrect API key provided")
				return
			}

			/* 额度用完的请求在到达上游之前就拒绝。库里的累计值不是全部花费：还
			   在跑的请求不知道要花多少，刚结束的请求用量还没由批量写入器提交。
			   这两部分都要算上；只看累计值的话，同时涌来的请求读到同一个数、
			   看到同样的余量，全部放行，同时来多少就超支多少。

			   跨过上限的那个请求仍让它跑完：花了多少，要等响应结束才知道。 */
			reservation, admitted := quotas.Admit(credential.TokenID,
				credential.UsedTokens, credential.LimitTokens)
			defer reservation.Release()
			if !admitted {
				// 提示里给的是库里的累计值，不是准入时衡量的数。准入的数含有
				// 在途请求的暂估用量，把它当「已用」报出来，管理员查不到能对
				// 上的记录，数值还随当时的并发变化。
				writeDownstreamQuotaRejection(w, anthropic,
					models.QuotaExceededMessage(credential.UsedTokens, *credential.LimitTokens))
				return
			}

			/* 限速排在额度之后检查，这样额度用完的令牌报的是额度而不是限速：
			   额度提示告诉调用方，凭证本身已经没有额度，这种状况更持久。限速
			   表达式每个请求都解析一次。它写入时通过了校验，在这里解析失败，
			   说明有人绕过接口改了这一行；配置错误不是调用方能修的，所以放行
			   而不拒绝。 */
			if credential.RateLimit != nil {
				if parsed, err := ratelimit.ParseRateLimit(*credential.RateLimit); err == nil {
					if !limiter.Check(credential.TokenID, parsed) {
						writeDownstreamRateLimitRejection(w, anthropic, *credential.RateLimit)
						return
					}
				}
			}

			ctx := context.WithValue(r.Context(), downstreamAuthKey, DownstreamAuth{
				TokenID:        credential.TokenID,
				TokenName:      credential.TokenName,
				ClientType:     DetectClientType(r, anthropic),
				DeclaredClient: declaredClient(r),
				GroupID:        credential.GroupID,
				UsedTokens:     credential.UsedTokens,
				LimitTokens:    credential.LimitTokens,
				AllowedModels:  credential.AllowedModels,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeDownstreamRejection(w http.ResponseWriter, anthropic bool, status int, message string) {
	writeDownstreamError(w, anthropic, status, message, "invalid_api_key", "authentication_error")
}

// QuotaExhaustedCode 放在拒绝响应的顶层，表示令牌额度已用完。不认识两家厂商错误
// 格式的调用方可以按它分支。
const QuotaExhaustedCode = "API_KEY_QUOTA_EXHAUSTED"

// QuotaExhaustedMessage 是随错误码一起给出的概述，给管理员看。具体数字仍放在
// 内层的 error 里，供厂商 SDK 读取。
const QuotaExhaustedMessage = "API key 额度已用完"

// writeDownstreamQuotaRejection 返回额度用完的拒绝。
//
// 错误类型有意和凭证错误区分开：读到 invalid_api_key 的客户端理应停下来，等人换
// Key；额度用完则靠调高上限或重置用量解决。两家厂商都有专门对应这种情况的限速
// 格式，直接沿用。
//
// 响应正文把拒绝写了两遍。厂商 SDK 只看 `error` 里面，所以那个格式必须保留；
// 针对本网关编写的调用方改看顶层的 code，不必知道这条路由说的是哪家的协议。
func writeDownstreamQuotaRejection(w http.ResponseWriter, anthropic bool, detail string) {
	body := map[string]any{
		"code":    QuotaExhaustedCode,
		"message": QuotaExhaustedMessage,
	}
	if anthropic {
		body["type"] = "error"
		body["error"] = map[string]string{"type": "rate_limit_error", "message": detail}
	} else {
		body["error"] = map[string]string{
			"message": detail,
			"type":    "insufficient_quota",
			"code":    "insufficient_quota",
		}
	}
	apperr.WriteJSON(w, http.StatusTooManyRequests, body)
}

// RateLimitedCode 放在拒绝响应的顶层，表示请求超出限速，和 QuotaExhaustedCode
// 对应：不认识两家厂商错误格式的调用方可以按它分支。
const RateLimitedCode = "API_KEY_RATE_LIMITED"

// RateLimitedMessage 是随错误码一起给出的概述，给管理员看。
const RateLimitedMessage = "API key 请求频率超限"

// writeDownstreamRateLimitRejection 返回因超出令牌限速而拒绝的响应。
//
// 它和额度拒绝不同，会自行恢复：调用方只要等窗口滑过去。内层的 message 写明
// 设定的限速，客户端可以据此估计要等多久。两家的协议都用各自的限速格式，SDK 的
// 重试逻辑认的正是它。
func writeDownstreamRateLimitRejection(w http.ResponseWriter, anthropic bool, rateLimit string) {
	detail := fmt.Sprintf("请求频率超过限制（%s），请稍后重试", rateLimit)
	body := map[string]any{
		"code":    RateLimitedCode,
		"message": RateLimitedMessage,
	}
	if anthropic {
		body["type"] = "error"
		body["error"] = map[string]string{"type": "rate_limit_error", "message": detail}
	} else {
		body["error"] = map[string]string{
			"message": detail,
			"type":    "rate_limit_exceeded",
			"code":    "rate_limit_exceeded",
		}
	}
	apperr.WriteJSON(w, http.StatusTooManyRequests, body)
}

func writeDownstreamError(w http.ResponseWriter, anthropic bool, status int,
	message, openAIType, anthropicType string) {
	if anthropic {
		apperr.WriteJSON(w, status, map[string]any{
			"type":  "error",
			"error": map[string]string{"type": anthropicType, "message": message},
		})
		return
	}
	apperr.WriteJSON(w, status, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    openAIType,
			"code":    openAIType,
		},
	})
}

// isPiUserAgent 判断 user-agent 是否来自编码工具 pi。
//
// 按前缀匹配，不按子串。这里的其他客户端用子串都没问题，唯独它不行："pi" 只有两
// 个字母，copilot、rapidapi 和以后还会出现的许多工具，名字里都含有它。线上
// 见到的形式是 "pi (linux 6.1.0; x64)"；带斜杠的和单独一个 pi 也接受，以后加上
// 版本后缀时才不会悄悄认不出来。
func isPiUserAgent(userAgent string) bool {
	return userAgent == "pi" ||
		strings.HasPrefix(userAgent, "pi ") ||
		strings.HasPrefix(userAgent, "pi/") ||
		strings.HasPrefix(userAgent, "pi-coding-agent")
}

// maxProductLen 限制从 user-agent 取出的标签长度，因为标签会存进每个日志行。
// 产品名一般远没有这么长。
const maxProductLen = 32

// userAgentProduct 返回 user-agent 里第一个产品名的小写形式：版本号、注释或下
// 一个产品之前的那个 token（RFC 9110 §10.1.5）。开头不是 token，或者 token
// 太长、不可能是名字时返回 ""，所以标签总是客户端发来的完整名字。
//
// 例如 "pi (linux; x64)" → "pi"，"DeepSeek Harness/0.1" → "deepseek"，
// "evo/0.1.0" → "evo"
func userAgentProduct(userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	end := strings.IndexFunc(userAgent, func(r rune) bool { return !isTokenChar(r) })
	if end < 0 {
		end = len(userAgent)
	}

	if end == 0 || end > maxProductLen {
		return ""
	}
	return strings.ToLower(userAgent[:end])
}

// isTokenChar 判断 r 是否为 HTTP token 允许的字符（RFC 9110 §5.6.2）。这些字符
// 都是 ASCII，所以 token 的字节长度就是字符数。
func isTokenChar(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' ||
		strings.ContainsRune("!#$%&'*+-.^_`|~", r)
}

// declaredClientHeader 在 user-agent 借用别的客户端名义时，报出请求背后真正的
// 客户端，例如 evo 发的是 "pi/1.9.0"。网关只记日志，从不转发。
const declaredClientHeader = "X-Real-Client"

// maxDeclaredClientRunes 限制声明名的长度：它是调用方提供的文本，会存进每个
// 日志行。
const maxDeclaredClientRunes = 64

// declaredClient 读取 X-Real-Client。值为空白、过长、不是 UTF-8 或含控制字符时，
// 整个丢弃而不截断，存下的名字就一定是客户端真正发来的。
func declaredClient(r *http.Request) string {
	name := strings.TrimSpace(r.Header.Get(declaredClientHeader))
	if len(name) > maxDeclaredClientRunes*utf8.UTFMax || !utf8.ValidString(name) ||
		utf8.RuneCountInString(name) > maxDeclaredClientRunes ||
		strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return ""
	}
	return name
}

// DetectClientType 根据 originator 和 user-agent 头给调用方贴标签。
func DetectClientType(r *http.Request, anthropic bool) string {
	originator := strings.ToLower(r.Header.Get("originator"))
	userAgent := strings.ToLower(r.Header.Get("user-agent"))

	switch {
	case strings.Contains(originator, "codex desktop"):
		return "codex-desktop"
	case strings.Contains(originator, "codex-tui"):
		return "codex-tui"
	case strings.Contains(userAgent, "codex desktop"):
		return "codex-desktop"
	case strings.Contains(userAgent, "codex-tui"):
		return "codex-tui"
	case strings.Contains(userAgent, "opencode"):
		return "opencode"
	case strings.Contains(originator, "zcode") || strings.Contains(userAgent, "zcode"):
		return "zcode"
	case strings.Contains(originator, "qoder") || strings.Contains(userAgent, "qoder"):
		return "qoder"
	// 放在 Anthropic 分支之前。那个分支看的是路径和 anthropic-version 头，不看
	// 是谁发的请求：pi 走 Messages API 时仍然是 pi，原先却记成了 claude。
	//
	// pi 冒充其他客户端时，请求有意留给那个客户端的分支，例如它走 Anthropic
	// OAuth 时必须用 claude-cli 的 user-agent。上游得到的说法是对方为
	// claude-cli，日志要是另有说法，记的就是一个没人发过的请求。
	case isPiUserAgent(userAgent):
		return "pi"
	// 线上见到的是 "deepseek-harness/0.2.1-rc.5
	// (+https://github.com/deepseek-ai/deepseek-harness)"。放在 Anthropic 分支
	// 之前，理由和 pi 一样。
	case strings.Contains(userAgent, "deepseek-harness"):
		return "dsh"
	case strings.Contains(originator, "codex") || strings.Contains(userAgent, "codex"):
		return "codex"
	case strings.Contains(userAgent, "claude"):
		return "claude"
	}

	// 规则都认不出的客户端，就用 user-agent 里给出的名字。
	if product := userAgentProduct(r.Header.Get("user-agent")); product != "" {
		return product
	}

	// 协议说明调用方怎么说话，不说明它是谁，所以只有 user-agent 给不出名字时，
	// 才按协议贴标签。
	if anthropic || r.Header.Get("anthropic-version") != "" {
		return "claude"
	}
	return "unknown"
}

// extractDownstreamToken 读取 Bearer 令牌；Anthropic 风格的请求读不到时，退回
// x-api-key。
func extractDownstreamToken(r *http.Request, anthropic bool) (string, bool) {
	authorization := r.Header.Get("authorization")
	if scheme, credentials, found := strings.Cut(authorization, " "); found &&
		strings.EqualFold(scheme, "bearer") {
		if token := strings.TrimSpace(credentials); token != "" {
			return token, true
		}
	}
	if !anthropic {
		return "", false
	}
	if token := strings.TrimSpace(r.Header.Get("x-api-key")); token != "" {
		return token, true
	}
	return "", false
}

// DownstreamCredential 是已认证令牌的路由和额度状态。
type DownstreamCredential struct {
	TokenID     int64
	TokenName   string
	GroupID     int64
	UsedTokens  int64
	LimitTokens *int64
	// RateLimit 是存储的限速表达式（"100/m"），不限速时为 nil。
	RateLimit *string
	// AllowedModels 为空时，令牌可以请求任何模型。
	AllowedModels []string
}

// LookupEnabledDownstreamToken 查出令牌对应的行。
//
// 过期的行在这里就过滤掉，不单独报告，所以过期的令牌和停用的、不存在的没有区别。
// 否则错误正文就成了探测手段，能试出哪些令牌曾经存在。
//
// 额度用完有意不在这里过滤，由调用方单独报告：凭证只是没额度了，就该明说，不该
// 看着像 Key 填错了。
//
// 摘要每个请求都现查，前面没有任何缓存，所以控制台改写令牌值时不用做失效处理：
// 写入一提交，旧值就不能再认证。
func LookupEnabledDownstreamToken(ctx context.Context, database *sql.DB,
	token string) (DownstreamCredential, bool, error) {
	if token == "" {
		return DownstreamCredential{}, false, nil
	}

	// 早于分组功能的行，或者分组在库里被直接删掉的行，按默认分组处理，而不是
	// 当作没有分组：什么渠道都到不了的令牌，看上去会像路由出了 bug，而不像
	// 有意的配置。
	var credential DownstreamCredential
	var storedGroupID, storedLimit sql.NullInt64
	var storedRateLimit sql.NullString
	var storedAllowedModels string
	err := database.QueryRowContext(ctx,
		`SELECT id, name, group_id, COALESCE(used_tokens, 0), limit_tokens, rate_limit,
		COALESCE(allowed_models, '[]')
		FROM api_tokens
        WHERE token_hash = ? AND enabled = 1
          AND (expires_at IS NULL OR expires_at > datetime('now'))`,
		db.TokenDigest(token)).
		Scan(&credential.TokenID, &credential.TokenName, &storedGroupID,
			&credential.UsedTokens, &storedLimit, &storedRateLimit, &storedAllowedModels)
	if errors.Is(err, sql.ErrNoRows) {
		return DownstreamCredential{}, false, nil
	}
	if err != nil {
		return DownstreamCredential{}, false, err
	}

	credential.GroupID = models.DefaultGroupID
	if storedGroupID.Valid && storedGroupID.Int64 > 0 {
		credential.GroupID = storedGroupID.Int64
	}
	if storedLimit.Valid && storedLimit.Int64 > 0 {
		credential.LimitTokens = &storedLimit.Int64
	}
	if storedRateLimit.Valid && storedRateLimit.String != "" {
		credential.RateLimit = &storedRateLimit.String
	}
	// 格式错误的列表只可能来自绕过接口的改动，按不限制处理，与格式错误的限速
	// 照样放行一致。
	var allowed []string
	if err := json.Unmarshal([]byte(storedAllowedModels), &allowed); err == nil {
		credential.AllowedModels = allowed
	}
	return credential, true, nil
}
