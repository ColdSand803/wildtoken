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
		"codex-tui/0.144.3":          "codex-tui",
		"Codex Desktop/0.144.2":      "codex-desktop",
		"codex-cli/0.1":              "codex",
		"opencode/1.0":               "opencode",
		"claude-cli/1.0":             "claude",
		"pi (win32 10.0.19045; x64)": "pi",
		"pi/0.1.0":                   "pi",
		"pi":                         "pi",
		"pi-desktop/1.0":             "pi",
		"pip/23.0":                   "pip",
		"api-client/1.0":             "api-client",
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
	// The first is the shape observed in production; the rest guard the
	// prefixes the matcher also accepts.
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

// pi speaking the Messages API was being filed as claude, because that branch
// keys on the protocol rather than on who sent the request.
func TestPiOnTheAnthropicPathIsNotFiledAsClaude(t *testing.T) {
	request := requestWithHeaders(map[string]string{
		"user-agent":        "pi (linux 7.2.2-arch1-1; x64)",
		"anthropic-version": "2023-06-01",
	})
	if got := DetectClientType(request, true); got != "pi" {
		t.Errorf("pi on the Anthropic path gave %q, want pi", got)
	}
}

// pi impersonating another client is that client as far as the upstream is
// concerned, and the log has to agree with what was actually sent.
func TestPiImpersonatingAnotherClientKeepsThatLabel(t *testing.T) {
	claudeChannel := requestWithHeaders(map[string]string{
		"user-agent": "claude-cli/2.1.251 (external, cli)",
	})
	if got := DetectClientType(claudeChannel, true); got != "claude" {
		t.Errorf("a claude-cli user-agent gave %q, want claude", got)
	}
}

// The user-agent is the one observed in production.
func TestRecognizesDeepseekHarnessOnEitherProtocol(t *testing.T) {
	const userAgent = "deepseek-harness/0.2.1-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)"

	responses := requestWithHeaders(map[string]string{"user-agent": userAgent})
	if got := DetectClientType(responses, false); got != "dsh" {
		t.Errorf("deepseek-harness gave %q, want dsh", got)
	}

	// The Anthropic branch keys on the protocol, not the sender.
	messages := requestWithHeaders(map[string]string{
		"user-agent":        userAgent,
		"anthropic-version": "2023-06-01",
	})
	if got := DetectClientType(messages, true); got != "dsh" {
		t.Errorf("deepseek-harness on the Anthropic path gave %q, want dsh", got)
	}
}

// "pi" is two letters, and a substring match would claim every client that
// happens to contain them.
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

// A client no rule knows is named by the first product in its user-agent. The
// user-agents are ones observed in production.
func TestAnUnknownClientIsNamedByItsUserAgent(t *testing.T) {
	for userAgent, want := range map[string]string{
		"evo/0.1.0":           "evo",
		"spore/0.1.1":         "spore",
		"Python-urllib/3.14":  "python-urllib",
		"undici":              "undici",
		"pie-cache-check/1.0": "pie-cache-check",
		// Only the first product counts.
		"WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0": "workbuddy",
		// A space ends a token, even one the client meant to go on.
		"DeepSeek Harness/0.1": "deepseek",
	} {
		request := requestWithHeaders(map[string]string{"user-agent": userAgent})
		if got := DetectClientType(request, false); got != want {
			t.Errorf("user-agent %q gave %q, want %q", userAgent, got, want)
		}
	}
}

// A label is a whole name the client sent: never a version, a comment, or a
// name cut short.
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

// The Anthropic branch keys on the protocol, so it yields to any name the
// user-agent gives and labels only a caller that names nothing.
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

// X-Real-Client names the client behind a borrowed user-agent. A value that
// cannot be stored as sent is dropped whole, never cut.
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

// The declaration sits beside the detected label, it does not replace it: the
// label still says what the upstream was told.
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
	// x-api-key is only accepted on the Anthropic path.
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
	// A row whose digest is the digest of the empty string must not turn an
	// absent credential into a valid one.
	insertToken(t, database, "empty", "", nil)

	if _, found, err := LookupEnabledDownstreamToken(
		context.Background(), database, ""); err != nil || found {
		t.Errorf("an empty token authenticated: found=%v err=%v", found, err)
	}
}

func TestALapsedExpiryStopsAuthenticatingWithoutTouchingEnabled(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	// Three enabled rows differing only in expiry: none, future, past.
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

	// The row is still there and still enabled — expiry is a separate axis from
	// the operator's on/off switch, so it can be renewed in place.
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

	// A forwarded loopback address must not be classified as loopback, or any
	// caller could claim it and count against the operator's own gate.
	forgedLoopback := requestWithHeaders(map[string]string{"x-forwarded-for": "127.0.0.1"})
	forgedLoopback.RemoteAddr = "10.0.0.1:5000"
	if client := adminClient(forgedLoopback, "x-forwarded-for"); client.Kind != authstate.ClientRemote {
		t.Error("a forwarded loopback address was not classified as remote")
	}

	// A peer that reached the port directly off the internet is not a proxy, so
	// its header is ignored and it is tracked by the address it actually came
	// from. Otherwise it could rotate the header per request and never build up
	// the failure streak that blocks it.
	direct := requestWithHeaders(map[string]string{"x-forwarded-for": "198.51.100.4"})
	direct.RemoteAddr = "203.0.113.9:5000"
	client := adminClient(direct, "x-forwarded-for")
	if client.Kind != authstate.ClientRemote {
		t.Error("a direct caller was not classified as remote")
	}
	if client.Addr != netip.MustParseAddr("203.0.113.9") {
		t.Errorf("client address = %v, want the peer address rather than its own claim", client.Addr)
	}

	// Only the last entry of a chain is honored: it is the one the proxy wrote.
	// A proxy that appends leaves the first to the caller, who could name a
	// fresh address per attempt.
	chained := requestWithHeaders(map[string]string{"x-forwarded-for": "203.0.113.7, 198.51.100.4"})
	chained.RemoteAddr = "10.0.0.1:5000"
	if got := adminClient(chained, "x-forwarded-for").Addr; got != netip.MustParseAddr("198.51.100.4") {
		t.Errorf("forwarded address = %v, want the last entry of the chain", got)
	}

	// Without a configured header the peer address decides, so a real loopback
	// caller is still recognised as one.
	unconfigured := requestWithHeaders(map[string]string{"x-forwarded-for": "203.0.113.7"})
	unconfigured.RemoteAddr = "127.0.0.1:5000"
	if client := adminClient(unconfigured, ""); client.Kind != authstate.ClientLoopback {
		t.Error("an unconfigured header let a caller override its identity")
	}
}
