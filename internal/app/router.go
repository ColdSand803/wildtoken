package app

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/handlers"
	"github.com/liguangsheng/wildtoken/internal/middleware"
)

// noStoreCacheControl keeps the console and its assets from being cached, so an
// upgraded build is picked up on the next request rather than after a hard
// reload.
const noStoreCacheControl = "no-store, no-cache, must-revalidate, max-age=0"

// NewRouter builds the complete HTTP surface.
func NewRouter(state *appstate.State) http.Handler {
	router := chi.NewRouter()

	// Everything but the relay below, whose responses are the upstream's and
	// pass through as they came.
	console := router.With(securityHeaders)

	console.Get("/health", handlers.HealthCheck(state))
	console.Get("/health/active", handlers.ActiveCount(state))
	console.Get("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/console", http.StatusSeeOther)
	})
	console.Get("/console", serveConsoleFile(state.Settings.ResourcePath("web", "dist", "index.html")))
	console.Mount("/console/assets", noStore(http.StripPrefix("/console/assets",
		http.FileServer(http.Dir(state.Settings.ResourcePath("web", "dist", "assets"))))))
	console.Get("/api/themes", handlers.ListPublicThemePacks(state))

	// Outside the admin group: Prometheus authenticates with its own bearer token,
	// not the console's x-admin-token. Disabled by default, and 404 when disabled so
	// the endpoint's existence is not confirmed to a scanner.
	router.Get("/metrics", handlers.PrometheusMetrics(state))

	console.Mount("/static", noStore(http.StripPrefix("/static",
		noDirectoryListing(http.FileServer(http.Dir(state.Settings.ResourcePath("static")))))))
	console.Mount("/theme-packs", noStore(http.StripPrefix("/theme-packs",
		serveThemePackCSS(state.Settings.Themes.Dir))))
	// Saved generated images. Public on purpose: <img> and a pasted link cannot
	// send the admin header, and the 128-bit random name is the access check.
	console.Mount("/images", state.Images.Handler())

	console.Group(func(admin chi.Router) {
		admin.Use(middleware.RequireAdmin(state.Credentials, state.Settings.Admin.ClientIPHeader))
		mountAdminRoutes(admin, state)
	})

	// Only the downstream compatibility API is intentionally cross-origin. The
	// browser admin console is same-origin, so exposing its credentialed
	// endpoints through permissive CORS would needlessly widen the attack
	// surface.
	router.Group(func(proxyRoutes chi.Router) {
		proxyRoutes.Use(allowAnyOrigin)
		proxyRoutes.Use(middleware.RequireDownstream(state.DB, state.TokenRateLimiter, state.Quotas))
		proxyRoutes.Get("/v1/models", handlers.ListModelsHandler(state))
		proxyRoutes.Handle("/v1/*", handlers.ProxyHandler(state))
	})

	return router
}

func mountAdminRoutes(router chi.Router, state *appstate.State) {
	router.Route("/api/admin", func(admin chi.Router) {
		admin.Route("/settings", func(settings chi.Router) {
			settings.Get("/", handlers.AdminGetRuntimeSettings(state))
			settings.Put("/", handlers.AdminUpdateRuntimeSettings(state))
			settings.Post("/admin-token/rotate", handlers.AdminRotateAdminToken(state))

			settings.Get("/model-test-prompts", handlers.AdminListModelTestPromptTemplates(state))
			settings.Post("/model-test-prompts", handlers.AdminCreateModelTestPromptTemplate(state))
			settings.Patch("/model-test-prompts/{id}", handlers.AdminUpdateModelTestPromptTemplate(state))
			settings.Delete("/model-test-prompts/{id}", handlers.AdminDeleteModelTestPromptTemplate(state))
		})

		admin.Post("/debug", handlers.AdminDebugRoute(state))
		admin.Get("/system", handlers.AdminSystemInfo(state))
		admin.Get("/system/metrics", handlers.AdminRuntimeMetrics(state))
		admin.Mount("/debug/pprof", adminPprofHandler())

		// Portable configuration migration. Deliberately its own route group rather
		// than hung off /upstreams like the channel-only export: it also carries
		// groups, token policies and settings, and the checklist asks for it to be
		// authorized and audited separately from disaster recovery below.
		admin.Route("/config", func(migration chi.Router) {
			migration.Post("/export", handlers.AdminExportConfig(state))
			migration.Post("/import", handlers.AdminImportConfig(state))
		})

		// Disaster recovery, kept apart from /config above. A configuration import
		// writes named settings into a running instance; a restore replaces every row
		// it has, including the request log and the admin credential. Sharing a route
		// group would mean one audit line and one authorization for two operations
		// whose consequences are not comparable.
		admin.Route("/disaster-recovery", func(recovery chi.Router) {
			recovery.Get("/info", handlers.AdminBackupInfo(state))
			recovery.Post("/backup", handlers.AdminCreateBackup(state))
			recovery.Post("/restore", handlers.AdminRestoreBackup(state))
			recovery.Delete("/restore", handlers.AdminCancelRestore(state))
		})

		admin.Route("/upstreams", func(upstreams chi.Router) {
			upstreams.Post("/fetch-models", handlers.AdminFetchModelsPreview(state))
			upstreams.Post("/export", handlers.AdminExportUpstreams(state))
			upstreams.Post("/import", handlers.AdminImportUpstreams(state))
			// Registered before the /{id} routes so "probe-all" is not captured
			// as a channel id.
			upstreams.Post("/probe-all", handlers.AdminProbeAllUpstreams(state))
			upstreams.Get("/probe-all", handlers.AdminLastProbeResults(state))
			upstreams.Get("/", handlers.AdminListUpstreams(state))
			upstreams.Post("/", handlers.AdminCreateUpstream(state))
			upstreams.Get("/{id}", handlers.AdminGetUpstream(state))
			upstreams.Get("/{id}/credential", handlers.AdminRevealUpstreamKey(state))
			upstreams.Put("/{id}", handlers.AdminUpdateUpstream(state))
			upstreams.Delete("/{id}", handlers.AdminDeleteUpstream(state))
			upstreams.Patch("/{id}/enabled", handlers.AdminSetUpstreamEnabled(state))
			upstreams.Patch("/{id}/archived", handlers.AdminSetUpstreamArchived(state))
			upstreams.Patch("/{id}/priority", handlers.AdminSetUpstreamPriority(state))
			upstreams.Post("/{id}/test", handlers.AdminTestUpstream(state))
			upstreams.Post("/{id}/test-model", handlers.AdminTestUpstreamModel(state))
			upstreams.Post("/{id}/debug", handlers.AdminDebugUpstream(state))
			upstreams.Post("/{id}/models", handlers.AdminFetchUpstreamModels(state))
			upstreams.Post("/{id}/balance", handlers.AdminFetchUpstreamBalance(state))
			upstreams.Post("/{id}/balance/sub2api", handlers.AdminFetchUpstreamSub2APIBalance(state))
			upstreams.Get("/stats", handlers.AdminGetUpstreamsStats(state))
			upstreams.Get("/health", handlers.AdminUpstreamHealthHistory(state))
			upstreams.Get("/routing", handlers.AdminUpstreamsRouting(state))
		})

		admin.Route("/groups", func(groups chi.Router) {
			groups.Get("/", handlers.AdminListGroups(state))
			groups.Post("/", handlers.AdminCreateGroup(state))
			groups.Get("/{id}", handlers.AdminGetGroup(state))
			groups.Put("/{id}", handlers.AdminUpdateGroup(state))
			groups.Delete("/{id}", handlers.AdminDeleteGroup(state))
		})

		admin.Route("/tokens", func(tokens chi.Router) {
			tokens.Get("/", handlers.AdminListTokens(state))
			tokens.Post("/", handlers.AdminCreateToken(state))
			tokens.Get("/{id}", handlers.AdminGetToken(state))
			tokens.Put("/{id}", handlers.AdminUpdateToken(state))
			tokens.Delete("/{id}", handlers.AdminDeleteToken(state))
			tokens.Patch("/{id}/enabled", handlers.AdminSetTokenEnabled(state))
			tokens.Post("/{id}/usage/reset", handlers.AdminResetTokenUsage(state))
		})

		admin.Route("/logs", func(logs chi.Router) {
			logs.Post("/active/{id}/cancel", handlers.AdminCancelActiveRequest(state))
			logs.Get("/", handlers.AdminListLogs(state))
			logs.Get("/stream", handlers.AdminStreamLogs(state))
			logs.Get("/token-usage", handlers.AdminTokenUsageStats(state))
			logs.Get("/top", handlers.AdminTopLogStats(state))
			logs.Get("/overview", handlers.AdminLogOverview(state))
			logs.Get("/daily", handlers.AdminDailyUsage(state))
			logs.Get("/clients", handlers.AdminListLogClientTypes(state))
			logs.Get("/options", handlers.AdminLogOptions(state))
			logs.Get("/{id}", handlers.AdminGetLogDetail(state))
			logs.Get("/{id}/attempts", handlers.AdminListLogAttempts(state))
			logs.Get("/{id}/snapshots/{field}", handlers.AdminGetLogSnapshot(state))
		})
	})
}

// serveThemePackCSS serves the stylesheets under the configured theme directory.
//
// A plain FileServer over that directory answered any path ending in a slash
// with a listing of it, and this route is deliberately outside the admin
// credential. The directory is whatever the operator configured — the
// WILDTOKEN_THEME_DIR override accepts any path at all — so the listing named
// every file under it to anyone who asked.
//
// What remains reachable is any .css file anywhere below that directory,
// including through a symlink pointing out of it. That is wider than the
// manifests describe; it is bounded to a file type the console actually loads,
// which is what closes the enumeration. Pointing the theme directory at
// something that is not a theme directory is still the operator's to get right.
func serveThemePackCSS(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ".css") {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})
}

// noDirectoryListing refuses the trailing-slash paths a FileServer answers with
// a listing of the directory.
//
// The console needs the files under /static by name; nothing needs an index of
// them, and this route is outside the admin credential like the theme one.
//
// The mount point itself arrives with an empty path once its prefix is
// stripped, which the FileServer turns into "/" and lists.
func noDirectoryListing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("cache-control", noStoreCacheControl)
		next.ServeHTTP(w, r)
	})
}

func allowAnyOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("access-control-allow-origin", "*")
		header.Set("access-control-allow-methods", "*")
		// The wildcard never covers Authorization, which is how most clients
		// send their key, so a preflight is answered with the headers it asked
		// for. Answered with "*" alone, a browser refused every Bearer request.
		if requested := r.Header.Get("access-control-request-headers"); requested != "" {
			header.Set("access-control-allow-headers", requested)
			header.Add("vary", "access-control-request-headers")
		} else {
			header.Set("access-control-allow-headers", "*")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serveConsoleFile serves the console from its resolved resource path.
//
// The build output lives under web/dist; the bundle's asset paths are already
// prefixed with /console/ by Vite's base setting. A missing build is reported
// rather than served as an empty page, so the cause is visible instead of
// looking like a blank console.
func serveConsoleFile(index string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		html, err := os.ReadFile(index)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("Console build not found; run npm run build in web/"))
			return
		}
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Header().Set("cache-control", noStoreCacheControl)
		w.Header().Set("content-security-policy", consolePolicy(html))
		w.Write(html)
	}
}

// AdminURLFromSettings builds the browser-facing console URL.
//
// When the server binds on all interfaces (0.0.0.0 or ::), loopback is opened
// instead, because a wildcard address is not something a browser can visit.
func AdminURLFromSettings(host string, port uint16) string {
	switch host {
	case "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	// JoinHostPort brackets an IPv6 host; "::1:3100" is no address at all.
	return "http://" + net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(int(port))) + "/console"
}

// IsLoopbackBindHost reports whether a configured bind host only accepts local
// connections.
func IsLoopbackBindHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if inner, found := strings.CutPrefix(trimmed, "["); found {
		if closed, hasSuffix := strings.CutSuffix(inner, "]"); hasSuffix {
			trimmed = closed
		}
	}
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	address, err := netip.ParseAddr(trimmed)
	if err != nil {
		return false
	}
	return address.IsLoopback()
}
