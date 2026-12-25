package middleware

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/liguangsheng/wildtoken/internal/authstate"
	"github.com/liguangsheng/wildtoken/internal/db"
)

func requestWithHeaders(headers map[string]string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	return request
}

func TestDistinguishesCodexTUIAndDesktopWithOriginatorPrecedence(t *testing.T) {
	tui := requestWithHeaders(map[string]string{
		"originator": "codex-tui",
		"user-agent": "Codex Desktop/0.144.2",
	})
	if got := DetectClientType(tui, false); got != "codex-tui" {
		t.Errorf("client type = %q, want codex-tui from the originator", got)
	}

	desktop := requestWithHeaders(map[string]string{
		"originator": "Codex Desktop",
		"user-agent": "codex-tui/0.144.3",
	})
	if got := DetectClientType(desktop, false); got != "codex-desktop" {
		t.Errorf("client type = %q, want codex-desktop from the originator", got)
	}
}

func TestFallsBackToUserAgentAndPreservesOtherClientTypes(t *testing.T) {
	for userAgent, want := range map[string]string{
		"codex-tui/0.144.3":     "codex-tui",
		"Codex Desktop/0.144.2": "codex-desktop",
		"codex-cli/0.1":         "codex",
		"opencode/1.0":          "opencode",
		"claude-cli/1.0":        "claude",
	} {
		request := requestWithHeaders(map[string]string{"user-agent": userAgent})
		if got := DetectClientType(request, false); got != want {
			t.Errorf("user-agent %q gave %q, want %q", userAgent, got, want)
		}
	}

	if got := DetectClientType(requestWithHeaders(nil), true); got != "claude" {
		t.Errorf("an Anthropic path gave %q, want claude", got)
	}
	if got := DetectClientType(requestWithHeaders(nil), false); got != "unknown" {
		t.Errorf("an unlabeled caller gave %q, want unknown", got)
	}
	anthropicVersion := requestWithHeaders(map[string]string{"anthropic-version": "2023-06-01"})
	if got := DetectClientType(anthropicVersion, false); got != "claude" {
		t.Errorf("anthropic-version gave %q, want claude", got)
	}
}

func TestRecognizesZcodeAndQoderOnEitherProtocol(t *testing.T) {
	for _, client := range []struct {
		name      string
		userAgent string
	}{
		{name: "zcode", userAgent: "Zcode/1.2.3"},
		{name: "qoder", userAgent: "Qoder/0.9.1"},
	} {
		t.Run(client.name, func(t *testing.T) {
			for _, anthropic := range []bool{false, true} {
				request := requestWithHeaders(map[string]string{
					"user-agent":        client.userAgent,
					"anthropic-version": "2023-06-01",
				})
				if got := DetectClientType(request, anthropic); got != client.name {
					t.Errorf("Anthropic=%v, client type = %q, want %q", anthropic, got, client.name)
				}
			}
		})
	}
}

func TestRecognizesZcodeAndQoderFromOriginator(t *testing.T) {
	for _, client := range []string{"zcode", "qoder"} {
		request := requestWithHeaders(map[string]string{"originator": client})
		if got := DetectClientType(request, false); got != client {
			t.Errorf("originator %q gave %q, want %q", client, got, client)
		}
	}
}

func TestRecognizesPiFromItsUserAgent(t *testing.T) {
	// 第一个是线上见到的形式，其余的守住匹配器同样接受的前缀。
	for _, userAgent := range []string{
		"pi (linux 7.2.2-arch1-1; x64)",
		"pi (darwin 24.0.0; arm64)",
		"pi/1.2.3",
		"pi",
		"pi-coding-agent",
	} {
		request := requestWithHeaders(map[string]string{"user-agent": userAgent})
		if got := DetectClientType(request, false); got != "pi" {
			t.Errorf("user-agent %q gave %q, want pi", userAgent, got)
		}
	}
}

// pi 走 Messages API 时曾记成 claude，因为那个分支看的是协议，不看是谁发的请求。
func TestPiOnTheAnthropicPathIsNotFiledAsClaude(t *testing.T) {
	request := requestWithHeaders(map[string]string{
		"user-agent":        "pi (linux 7.2.2-arch1-1; x64)",
		"anthropic-version": "2023-06-01",
	})
	if got := DetectClientType(request, true); got != "pi" {
		t.Errorf("pi on the Anthropic path gave %q, want pi", got)
	}
}

// pi 冒充别的客户端时，在上游看来它就是那个客户端，日志必须和实际发出的内容一致。
func TestPiImpersonatingAnotherClientKeepsThatLabel(t *testing.T) {
	claudeChannel := requestWithHeaders(map[string]string{
		"user-agent": "claude-cli/2.1.251 (external, cli)",
	})
	if got := DetectClientType(claudeChannel, true); got != "claude" {
		t.Errorf("a claude-cli user-agent gave %q, want claude", got)
	}
}

// 这个 user-agent 是线上见到的。
func TestRecognizesDeepseekHarnessOnEitherProtocol(t *testing.T) {
	const userAgent = "deepseek-harness/0.2.1-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)"

	responses := requestWithHeaders(map[string]string{"user-agent": userAgent})
	if got := DetectClientType(responses, false); got != "dsh" {
		t.Errorf("deepseek-harness gave %q, want dsh", got)
	}

	// Anthropic 分支看的是协议，不看是谁发的。
	messages := requestWithHeaders(map[string]string{
		"user-agent":        userAgent,
		"anthropic-version": "2023-06-01",
	})
	if got := DetectClientType(messages, true); got != "dsh" {
		t.Errorf("deepseek-harness on the Anthropic path gave %q, want dsh", got)
	}
}

// "pi" 只有两个字母，按子串匹配，会把名字里碰巧含有它们的客户端全都算成 pi。
func TestClientsContainingPiAreNotMistakenForIt(t *testing.T) {
	for userAgent, want := range map[string]string{
		"GitHubCopilotChat/0.35.0": "githubcopilotchat",
		"rapidapi-client/1.0":      "rapidapi-client",
		"happing/2.0":              "happing",
		"pie/0.0.0":                "pie",
		"opencode/1.0":             "opencode",
	} {
		request := requestWithHeaders(map[string]string{"user-agent": userAgent})
		if got := DetectClientType(request, false); got != want {
			t.Errorf("user-agent %q gave %q, want %q", userAgent, got, want)
		}
	}
}

// 规则都认不出的客户端，以 user-agent 里的第一个产品名命名。这些 user-agent
// 都是线上见到的。
func TestAnUnknownClientIsNamedByItsUserAgent(t *testing.T) {
	for userAgent, want := range map[string]string{
		"evo/0.1.0":           "evo",
		"spore/0.1.1":         "spore",
		"Python-urllib/3.14":  "python-urllib",
		"undici":              "undici",
		"pie-cache-check/1.0": "pie-cache-check",
		// 只看第一个产品。
		"WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0": "workbuddy",
		// 空格就是 token 的结尾，哪怕客户端本意是名字还没完。
		"DeepSeek Harness/0.1": "deepseek",
	} {
		request := requestWithHeaders(map[string]string{"user-agent": userAgent})
		if got := DetectClientType(request, false); got != want {
			t.Errorf("user-agent %q gave %q, want %q", userAgent, got, want)
		}
	}
}

// 标签必须是客户端发来的完整名字：不能是版本号、注释，也不能是截断的名字。
func TestAUserAgentThatNamesNothingStaysUnknown(t *testing.T) {
	longest := strings.Repeat("a", 32)
	for _, userAgent := range []string{
		" \t ",
		"/1.0",
		"(compatible; bot)",
		"轻享/1.0",
		longest + "a/1.0",
	} {
		request := requestWithHeaders(map[string]string{"user-agent": userAgent})
		if got := DetectClientType(request, false); got != "unknown" {
			t.Errorf("user-agent %q gave %q, want unknown", userAgent, got)
		}
	}

	request := requestWithHeaders(map[string]string{"user-agent": longest + "/1.0"})
	if got := DetectClientType(request, false); got != longest {
		t.Errorf("a %d-character name gave %q, want it whole", len(longest), got)
	}
}

// Anthropic 分支看的是协议，所以 user-agent 给出了任何名字，它都要让位，只给没
// 报名字的调用方贴标签。
func TestAUserAgentNameOutranksTheAnthropicProtocol(t *testing.T) {
	spore := requestWithHeaders(map[string]string{
		"user-agent":        "spore/0.1.1",
		"anthropic-version": "2023-06-01",
	})
	if got := DetectClientType(spore, true); got != "spore" {
		t.Errorf("spore on the Anthropic path gave %q, want spore", got)
	}

	nameless := requestWithHeaders(map[string]string{
		"user-agent":        "(compatible)",
		"anthropic-version": "2023-06-01",
	})
	if got := DetectClientType(nameless, true); got != "claude" {
		t.Errorf("a nameless caller on the Anthropic path gave %q, want claude", got)
	}
}

// X-Real-Client 报出的，是借用 user-agent 背后真正的客户端。不能原样存下的值
// 整个丢弃，绝不截断。
func TestDeclaredClientIsTrimmedAndRejectedWholeWhenUnusable(t *testing.T) {
	longest := strings.Repeat("甲", 64)
	for _, tc := range []struct {
		name, value, want string
	}{
		{name: "absent"},
		{name: "blank", value: " \t "},
		{name: "client name", value: " \tevo\t ", want: "evo"},
		{name: "Unicode at maximum length", value: longest, want: longest},
		{name: "too long", value: longest + "乙"},
		{name: "invalid UTF-8", value: "evo\xff"},
		{name: "control character", value: "evo\x00pi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			if tc.value != "" {
				request.Header.Set("X-Real-Client", tc.value)
			}
			if got := declaredClient(request); got != tc.want {
				t.Errorf("declared client = %q, want %q", got, tc.want)
			}
		})
	}
}

// 声明和识别出的标签并存，不取代它：标签说的仍是上游得到的说法。
func TestADeclaredClientLeavesTheDetectedLabelAlone(t *testing.T) {
	request := requestWithHeaders(map[string]string{
		"user-agent":    "pi/1.9.0 (linux; node/v24.19.0; x64)",
		"x-real-client": "evo",
	})
	if got := DetectClientType(request, false); got != "pi" {
		t.Errorf("client type = %q, want pi", got)
	}
	if got := declaredClient(request); got != "evo" {
		t.Errorf("declared client = %q, want evo", got)
	}
}

func TestMissingOrEmptyCredentialsAreRejectedBeforeLookup(t *testing.T) {
	if _, ok := extractDownstreamToken(requestWithHeaders(nil), false); ok {
		t.Error("a request without credentials produced a token")
	}
	if _, ok := extractDownstreamToken(
		requestWithHeaders(map[string]string{"authorization": "Bearer"}), false); ok {
		t.Error("a bare Bearer scheme produced a token")
	}
	if _, ok := extractDownstreamToken(
		requestWithHeaders(map[string]string{"x-api-key": ""}), true); ok {
		t.Error("an empty x-api-key produced a token")
	}
	// 只有 Anthropic 路径才接受 x-api-key。
	if _, ok := extractDownstreamToken(
		requestWithHeaders(map[string]string{"x-api-key": "value"}), false); ok {
		t.Error("x-api-key was accepted outside the Anthropic path")
	}

	token, ok := extractDownstreamToken(
		requestWithHeaders(map[string]string{"authorization": "bEaReR valid-token-value"}), false)
	if !ok || token != "valid-token-value" {
		t.Errorf("token = %q (ok=%v), want the credential with a case-insensitive scheme", token, ok)
	}
}

func authTestDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { database.Close() })
	if err := db.Init(context.Background(), database); err != nil {
		t.Fatalf("init: %v", err)
	}
	return database
}

func insertToken(t *testing.T, database *sql.DB, name, plaintext string, expiresAt any) {
	t.Helper()
	digest := db.TokenDigest(plaintext)
	_, err := database.Exec(
		"INSERT INTO api_tokens (name, token, token_hash, token_preview, expires_at) VALUES (?, ?, ?, '…', ?)",
		name, digest, digest, expiresAt)
	if err != nil {
		t.Fatalf("insert token %s: %v", name, err)
	}
}

func TestAnEmptyTokenNeverAuthenticates(t *testing.T) {
	database := authTestDB(t)
	// 即使有一行的摘要正好是空字符串的摘要，没带凭证的请求也不能因此变成有效。
	insertToken(t, database, "empty", "", nil)

	if _, found, err := LookupEnabledDownstreamToken(
		context.Background(), database, ""); err != nil || found {
		t.Errorf("an empty token authenticated: found=%v err=%v", found, err)
	}
}

func TestALapsedExpiryStopsAuthenticatingWithoutTouchingEnabled(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	// 三行都已启用，只有有效期不同：不设、未来、过去。
	insertToken(t, database, "never", "token-never-expires", nil)
	insertToken(t, database, "future", "token-expires-later", "2099-01-01 00:00:00")
	insertToken(t, database, "lapsed", "token-already-expired", "2000-01-01 00:00:00")

	for _, plaintext := range []string{"token-never-expires", "token-expires-later"} {
		_, found, err := LookupEnabledDownstreamToken(ctx, database, plaintext)
		if err != nil || !found {
			t.Errorf("%s must still authenticate: found=%v err=%v", plaintext, found, err)
		}
	}

	if _, found, err := LookupEnabledDownstreamToken(
		ctx, database, "token-already-expired"); err != nil || found {
		t.Errorf("an expired token authenticated: found=%v err=%v", found, err)
	}

	// 这一行还在，也仍是启用的：有效期和管理员的启停开关是两回事，所以可以原地续期。
	var enabled int64
	if err := database.QueryRow(
		"SELECT enabled FROM api_tokens WHERE name = 'lapsed'").Scan(&enabled); err != nil {
		t.Fatalf("read enabled: %v", err)
	}
	if enabled != 1 {
		t.Errorf("enabled = %d, want the expiry to leave the switch alone", enabled)
	}
}

func TestADisabledTokenDoesNotAuthenticate(t *testing.T) {
	database := authTestDB(t)
	insertToken(t, database, "disabled", "token-disabled", nil)
	if _, err := database.Exec(
		"UPDATE api_tokens SET enabled = 0 WHERE name = 'disabled'"); err != nil {
		t.Fatalf("disable: %v", err)
	}

	if _, found, err := LookupEnabledDownstreamToken(
		context.Background(), database, "token-disabled"); err != nil || found {
		t.Errorf("a disabled token authenticated: found=%v err=%v", found, err)
	}
}

func TestForwardedAddressesAreParsedAndAlwaysTreatedAsRemote(t *testing.T) {
	for _, value := range []string{
		"203.0.113.7",
		"203.0.113.7:4321",
		"2001:db8::1",
		"[2001:db8::1]:4321",
		"[2001:db8::1]",
		"  203.0.113.7  ",
	} {
		if _, ok := parseForwardedAddr(value); !ok {
			t.Errorf("parseForwardedAddr(%q) failed", value)
		}
	}
	for _, value := range []string{"", "not-an-address", "example.test"} {
		if _, ok := parseForwardedAddr(value); ok {
			t.Errorf("parseForwardedAddr(%q) unexpectedly succeeded", value)
		}
	}

	// 转发头里的本机地址不能归为本机，否则任何调用方都能这样自称，把失败记到
	// 管理员自己的闸门上。
	forgedLoopback := requestWithHeaders(map[string]string{"x-forwarded-for": "127.0.0.1"})
	forgedLoopback.RemoteAddr = "10.0.0.1:5000"
	if client := adminClient(forgedLoopback, "x-forwarded-for"); client.Kind != authstate.ClientRemote {
		t.Error("a forwarded loopback address was not classified as remote")
	}

	// 从公网直连端口的对端不是代理，所以不理会它带的头，按它真正的来源地址跟踪。
	// 否则它每个请求换一个头，就永远攒不出足以拦下它的连续失败。
	direct := requestWithHeaders(map[string]string{"x-forwarded-for": "198.51.100.4"})
	direct.RemoteAddr = "203.0.113.9:5000"
	client := adminClient(direct, "x-forwarded-for")
	if client.Kind != authstate.ClientRemote {
		t.Error("a direct caller was not classified as remote")
	}
	if client.Addr != netip.MustParseAddr("203.0.113.9") {
		t.Errorf("client address = %v, want the peer address rather than its own claim", client.Addr)
	}

	// 转发链只认最后一段，那是代理写的。追加式的代理会把第一段留给调用方，它
	// 每次尝试都可以报一个新地址。
	chained := requestWithHeaders(map[string]string{"x-forwarded-for": "203.0.113.7, 198.51.100.4"})
	chained.RemoteAddr = "10.0.0.1:5000"
	if got := adminClient(chained, "x-forwarded-for").Addr; got != netip.MustParseAddr("198.51.100.4") {
		t.Errorf("forwarded address = %v, want the last entry of the chain", got)
	}

	// 没有配置转发头时以对端地址为准，真正的本机调用方仍要认得出来。
	unconfigured := requestWithHeaders(map[string]string{"x-forwarded-for": "203.0.113.7"})
	unconfigured.RemoteAddr = "127.0.0.1:5000"
	if client := adminClient(unconfigured, ""); client.Kind != authstate.ClientLoopback {
		t.Error("an unconfigured header let a caller override its identity")
	}
}
