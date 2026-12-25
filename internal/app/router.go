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

// noStoreCacheControl 禁止缓存控制台及其资源，升级后下一次请求就用上新构建，
// 不用强制刷新。
const noStoreCacheControl = "no-store, no-cache, must-revalidate, max-age=0"

// NewRouter 组装服务的全部 HTTP 路由。
func NewRouter(state *appstate.State) http.Handler {
	router := chi.NewRouter()

	// 除下面的中转外，其余路由都挂在这里。中转的响应来自上游，原样透传。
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

	console.Mount("/static", noStore(http.StripPrefix("/static",
		noDirectoryListing(http.FileServer(http.Dir(state.Settings.ResourcePath("static")))))))
	console.Mount("/theme-packs", noStore(http.StripPrefix("/theme-packs",
		serveThemePackCSS(state.Settings.Themes.Dir))))
	// 保存下来的生成图。有意公开：<img> 标签和粘贴出去的链接带不了管理员请求头，
	// 128 位的随机文件名就是访问校验。
	console.Mount("/images", state.Images.Handler())

	console.Group(func(admin chi.Router) {
		admin.Use(middleware.RequireAdmin(state.Credentials, state.Settings.Admin.ClientIPHeader))
		mountAdminRoutes(admin, state)
	})

	// 只有下游兼容 API 有意允许跨域。浏览器里的管理控制台是同源的，用宽松的
	// CORS 放开它那些要凭证的接口，只会平白扩大攻击面。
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

		admin.Route("/upstreams", func(upstreams chi.Router) {
			upstreams.Post("/fetch-models", handlers.AdminFetchModelsPreview(state))
			upstreams.Post("/export", handlers.AdminExportUpstreams(state))
			upstreams.Post("/import", handlers.AdminImportUpstreams(state))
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

// serveThemePackCSS 提供主题目录下的样式表。
//
// 以前直接对这个目录用 FileServer，凡是以斜杠结尾的路径都会返回目录列表，而这条
// 路由有意不要求管理员凭证。目录由管理员配置，WILDTOKEN_THEME_DIR 这个覆盖项又
// 接受任意路径，于是谁来请求都能看到目录下所有文件的名字。
//
// 现在能取到的是该目录下任意层级的 .css 文件，包括经符号链接指到目录外的。这比
// 清单描述的范围宽，但限定在控制台真正会加载的文件类型，也就堵住了枚举。别把
// 主题目录指到不是主题目录的地方，这一点仍由管理员自己负责。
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

// noDirectoryListing 拒绝以斜杠结尾的路径，FileServer 会对它们返回目录列表。
//
// 控制台按名字取 /static 下的文件，没有谁需要索引；这条路由和主题那条一样，不
// 要求管理员凭证。
//
// 访问挂载点本身时，去掉前缀后路径为空，FileServer 会把它变成 "/" 并列出目录。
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
		// 通配符从不包括 Authorization，而大多数客户端正是用它发 Key，所以预检
		// 请求问了哪些头，就答哪些头。以前只答 "*"，浏览器拒绝了所有 Bearer 请求。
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

// serveConsoleFile 从解析好的资源路径提供控制台页面。
//
// 构建产物在 web/dist 下，其中的资源路径已经由 Vite 的 base 设置加上 /console/
// 前缀。找不到构建产物时直接报出来，不返回空页面，这样看得到原因，而不是一个
// 空白的控制台。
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

// AdminURLFromSettings 生成在浏览器里打开的控制台地址。
//
// 服务监听全部网卡（0.0.0.0 或 ::）时改用本机地址，因为浏览器无法访问通配地址。
func AdminURLFromSettings(host string, port uint16) string {
	switch host {
	case "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	// JoinHostPort 会给 IPv6 主机加方括号；"::1:3100" 根本不是有效地址。
	return "http://" + net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(int(port))) + "/console"
}

// IsLoopbackBindHost 判断配置的监听主机是否只接受本机连接。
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
