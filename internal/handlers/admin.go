package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/authstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/metrics"
	"github.com/liguangsheng/wildtoken/internal/middleware"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/themes"
)

// Version 是系统信息接口返回的服务版本。
//
// 发布流程会解析这一行，核对标签是否一致，所以写法必须保持
// `const Version = "..."`。
const Version = "0.2.6"

// maxLogListOffset 限制按偏移分页的日志列表能翻到多深。
const maxLogListOffset int32 = 100_000

// maxLogSearchChars 限制日志搜索词的字符数。
const maxLogSearchChars = 200

// decodeJSON 读取 JSON 请求体，忽略 target 没有声明的字段。
//
// 放宽是为了旧版控制台和照着它写的脚本：提交的字段会比接口要读的多。渠道表单最
// 典型，新建和更新共用一张表单，新建时也带着只有更新才有的 `clear_api_key`。
func decodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	return decodeBody(w, r, target, false)
}

// decodeStrictJSON 还会拒绝未知字段：拼错字段名会报错，不会悄悄忽略。它只用于
// 客户端严格按声明的结构提交的载荷。
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, target any) error {
	return decodeBody(w, r, target, true)
}

func decodeBody(w http.ResponseWriter, r *http.Request, target any, rejectUnknown bool) error {
	// 传入 w，MaxBytesReader 才能在请求体超限时把连接标记为待关闭。以前传 nil，
	// 请求超限后还会在这条连接上继续读，而服务端接着又要复用它。
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024*1024))
	if rejectUnknown {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(target); err != nil {
		return apperr.BadRequest("invalid request body: " + err.Error())
	}
	return nil
}

// pathID 读取路径参数 {id}。
func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		return 0, apperr.BadRequest("id must be an integer")
	}
	return id, nil
}

// isUniqueViolation 判断是否违反了 UNIQUE 约束。控制台看到的应当是请求有误，
// 而不是内部错误。
func isUniqueViolation(err error) bool { return db.IsUniqueViolation(err) }

// HealthCheck 报告服务和数据库是否可用。
func HealthCheck(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := state.DB.ExecContext(r.Context(), "SELECT 1"); err != nil {
			apperr.WriteError(w, apperr.Database(err))
			return
		}
		apperr.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "ok", "service": "WildToken",
		})
	}
}

// ListPublicThemePacks 返回控制台可供选择的主题包。
func ListPublicThemePacks(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		packs, err := themes.ListPacks(state.Settings.Themes.Dir)
		if err != nil {
			apperr.WriteError(w, apperr.Internal("failed to read theme packs: "+err.Error()))
			return
		}
		apperr.WriteJSON(w, http.StatusOK, packs)
	}
}

// AdminGetRuntimeSettings 返回管理员可修改的当前运行策略。
func AdminGetRuntimeSettings(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		settings := state.Runtime.Get()
		apperr.WriteJSON(w, http.StatusOK, models.NewRuntimeSettingsOut(&settings))
	}
}

// AdminUpdateRuntimeSettings 核对 revision 后应用策略修改。
func AdminUpdateRuntimeSettings(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input models.RuntimeSettingsIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		updated, err := db.UpdateRuntimeSettings(r.Context(), state.DB, &input)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 并发的修改可能已经提交了更高的 revision，不能用这次的快照把它退回去。
		if current := state.Runtime.Get(); updated.Revision > current.Revision {
			state.Runtime.Set(updated)
		}
		apperr.WriteJSON(w, http.StatusOK, models.NewRuntimeSettingsOut(&updated))
	}
}

func AdminListModelTestPromptTemplates(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templates, err := db.ListModelTestPromptTemplates(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, templates)
	}
}

func AdminCreateModelTestPromptTemplate(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input models.ModelTestPromptTemplateIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		template, err := db.CreateModelTestPromptTemplate(r.Context(), state.DB, &input)
		if err != nil {
			if isUniqueViolation(err) {
				apperr.WriteError(w, apperr.BadRequest("prompt template name already exists"))
				return
			}
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusCreated, template)
	}
}

func AdminUpdateModelTestPromptTemplate(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.ModelTestPromptTemplateIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		template, found, err := db.UpdateModelTestPromptTemplate(r.Context(), state.DB, id, &input)
		if err != nil {
			// 改名撞上别的模板，答复和新建时重名一样。
			if isUniqueViolation(err) {
				apperr.WriteError(w, apperr.BadRequest("prompt template name already exists"))
				return
			}
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("model test prompt template not found"))
			return
		}
		apperr.WriteJSON(w, http.StatusOK, template)
	}
}

func AdminDeleteModelTestPromptTemplate(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		deleted, err := db.DeleteModelTestPromptTemplate(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !deleted {
			apperr.WriteError(w, apperr.NotFound("model test prompt template not found"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// AdminRotateAdminToken 核对版本后更换管理员凭证。
func AdminRotateAdminToken(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, ok := middleware.AdminAuthFrom(r.Context())
		if !ok {
			apperr.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}

		var input models.AdminTokenRotateIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !input.Confirm {
			apperr.WriteError(w, apperr.BadRequest("explicit confirmation is required"))
			return
		}

		token, err := input.ValidatedToken()
		if err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}
		hash, err := authstate.HashAdminToken(token)
		if err != nil {
			apperr.WriteError(w, apperr.Internal("could not hash admin credential"))
			return
		}

		credential, rotated, err := db.RotateAdminCredential(r.Context(), state.DB, hash,
			auth.CredentialVersion)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !rotated {
			apperr.WriteError(w, apperr.Conflict("admin credential version conflict"))
			return
		}

		// 凭证事务提交后才发布快照。即使并发的轮换没有按顺序完成，发布的版本也
		// 只增不减。
		state.Credentials.Publish(credential)
		w.WriteHeader(http.StatusNoContent)
	}
}

// AdminSystemInfo 返回服务、数据库和运行时的状态。
func AdminSystemInfo(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, err := state.DB.ExecContext(r.Context(), "SELECT 1")
		databaseOK := err == nil

		var databaseAllocatedBytes *int64
		if databaseOK {
			var allocated int64
			err := state.DB.QueryRowContext(r.Context(),
				"SELECT (SELECT page_count FROM pragma_page_count()) * (SELECT page_size FROM pragma_page_size())").
				Scan(&allocated)
			if err == nil {
				databaseAllocatedBytes = &allocated
			}
		}

		// 查不出的计数按零算，下面的速率也一样。
		totalLogCount, logCount24h, err := db.LogCounts(r.Context(), state.DB)
		if err != nil {
			totalLogCount, logCount24h = 0, 0
		}
		recentOneMinuteLogCount, err := db.RecentOneMinuteLogCount(r.Context(), state.DB)
		if err != nil {
			recentOneMinuteLogCount = 0
		}

		var enabledUpstreamCount, totalUpstreamCount int64
		if err := state.DB.QueryRowContext(r.Context(),
			"SELECT COALESCE(SUM(CASE WHEN enabled = 1 THEN 1 ELSE 0 END), 0), COUNT(*) FROM upstreams").
			Scan(&enabledUpstreamCount, &totalUpstreamCount); err != nil {
			// 页面照常显示，但光看上面的零，分不清是没查到还是一个渠道都没有。
			slog.Warn("could not count channels for the system info panel", "error", err)
		}

		settings := state.Runtime.Get()
		apperr.WriteJSON(w, http.StatusOK, models.SystemInfoOut{
			Service: "WildToken",
			Version: Version,
			// 启动时的值，不是实际生效的值：控制台把它显示在可编辑的运行时覆盖
			// 值旁边，说明「沿用」指的是多少。
			DefaultUpstreamTimeoutSeconds: state.Settings.Upstream.DefaultTimeoutSeconds,
			UptimeSeconds:                 uint64(time.Since(state.StartedAt).Seconds()),
			CurrentServerTime:             time.Now().Format(time.RFC3339),
			DatabaseOK:                    databaseOK,
			DatabaseAllocatedBytes:        databaseAllocatedBytes,
			TotalLogCount:                 totalLogCount,
			LogCount24h:                   logCount24h,
			EnabledUpstreamCount:          enabledUpstreamCount,
			TotalUpstreamCount:            totalUpstreamCount,
			RecentOneMinuteLogCount:       recentOneMinuteLogCount,
			RuntimeLogSettings: models.RuntimeLogSettingsSummary{
				LogBodyKeepCount: settings.LogBodyKeepCount,
				LogRetentionDays: settings.LogRetentionDays,
				LogBodyMaxBytes:  settings.LogBodyMaxBytes,
				Revision:         settings.Revision,
			},
			RuntimeMetrics: runtimeMetricsOut(state.Metrics.Snapshot()),
		})
	}
}

// AdminRuntimeMetrics 只返回进程内的计数器。
func AdminRuntimeMetrics(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apperr.WriteJSON(w, http.StatusOK, runtimeMetricsOut(state.Metrics.Snapshot()))
	}
}

func runtimeMetricsOut(snapshot metrics.Snapshot) models.RuntimeMetricsOut {
	return models.RuntimeMetricsOut{
		ActiveSSEStreams:          snapshot.ActiveSSEStreams,
		SSECompletedTotal:         snapshot.SSECompletedTotal,
		SSEClientDisconnectsTotal: snapshot.SSEClientDisconnectsTotal,
		SSERecentDisconnects10m:   snapshot.SSERecentDisconnects10m,
		SSEUpstreamErrorsTotal:    snapshot.SSEUpstreamErrorsTotal,
		LogQueueDepth:             snapshot.LogQueueDepth,
		LogWrittenTotal:           snapshot.LogWrittenTotal,
		LogWriteBatchesTotal:      snapshot.LogWriteBatchesTotal,
		LogDroppedTotal:           snapshot.LogDroppedTotal,
		LogWriteFailuresTotal:     snapshot.LogWriteFailuresTotal,
		SlowDBOperationsTotal:     snapshot.SlowDBOperationsTotal,
		Cleanup: models.RuntimeCleanupMetricsOut{
			Active:                  snapshot.CleanupActive,
			RunsTotal:               snapshot.CleanupRunsTotal,
			ErrorsTotal:             snapshot.CleanupErrorsTotal,
			RowsClearedTotal:        snapshot.CleanupRowsClearedTotal,
			BatchesTotal:            snapshot.CleanupBatchesTotal,
			CurrentRowsCleared:      snapshot.CleanupCurrentRowsCleared,
			CurrentBatches:          snapshot.CleanupCurrentBatches,
			LastStartedUnixSeconds:  snapshot.CleanupLastStartedUnixSeconds,
			LastFinishedUnixSeconds: snapshot.CleanupLastFinishedUnixSeconds,
			LastDurationMs:          snapshot.CleanupLastDurationMs,
			LastRowsCleared:         snapshot.CleanupLastRowsCleared,
		},
	}
}

// AdminListTokens 返回所有下游 API 令牌。
func AdminListTokens(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tokens, err := db.ListTokens(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, tokens)
	}
}

func AdminGetToken(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		token, found, err := db.GetToken(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("token not found"))
			return
		}
		apperr.WriteJSON(w, http.StatusOK, token)
	}
}

func AdminCreateToken(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		input := models.APITokenIn{Enabled: true}
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		created, err := db.CreateToken(r.Context(), state.DB, &input)
		if err != nil {
			if isUniqueViolation(err) {
				apperr.WriteError(w, apperr.BadRequest("token name or value already exists"))
				return
			}
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusCreated, created)
	}
}

func AdminUpdateToken(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		// 读一次，解码两次：先看写了哪些键，再取它们的值。
		var body json.RawMessage
		if err := decodeJSON(w, r, &body); err != nil {
			apperr.WriteError(w, err)
			return
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			apperr.WriteError(w, apperr.BadRequest("invalid request body: "+err.Error()))
			return
		}
		// 这是整体替换：漏写的字段直接拒绝，不会按最宽松的取值处理。
		if missing := models.MissingTokenFields(fields); len(missing) > 0 {
			apperr.WriteError(w, apperr.BadRequest("missing fields: "+strings.Join(missing, ", ")))
			return
		}
		var input models.APITokenUpdateIn
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			apperr.WriteError(w, apperr.BadRequest("invalid request body: "+err.Error()))
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		// UpdateToken 会读取现有的行来判断过期时间有没有改，NotFound 也由它
		// 返回，所以这里不用单独检查。
		updated, err := db.UpdateToken(r.Context(), state.DB, id, &input)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, updated)
	}
}

func AdminSetTokenEnabled(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.TokenEnabledIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		enabled, err := input.Value()
		if err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		if _, found, err := db.GetToken(r.Context(), state.DB, id); err != nil {
			apperr.WriteError(w, err)
			return
		} else if !found {
			apperr.WriteError(w, apperr.NotFound("token not found"))
			return
		}

		updated, err := db.SetTokenEnabled(r.Context(), state.DB, id, enabled)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, updated)
	}
}

// AdminResetTokenUsage 清零令牌的累计用量。
func AdminResetTokenUsage(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		updated, err := db.ResetTokenUsage(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, updated)
	}
}

func AdminDeleteToken(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		deleted, err := db.DeleteToken(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !deleted {
			apperr.WriteError(w, apperr.NotFound("token not found"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// AdminListLogs 返回一页请求日志。
func AdminListLogs(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		limit := clampInt32(queryInt32(query.Get("limit"), 50), 1, 200)
		// SQLite 处理 OFFSET 的方式是把前面的行扫过再丢掉。不设上限的话，一个
		// 请求就能走完整张日志表，期间一直占着连接池里为数不多的一个连接。要
		// 翻得深，应该用游标分页。
		offset := clampInt32(queryInt32(query.Get("offset"), 0), 0, maxLogListOffset)

		term := func(key string) *string {
			return boundedQueryString(query.Get(key), maxLogSearchChars)
		}
		filter := db.LogFilter{
			UpstreamID:   optionalQueryInt64(query.Get("upstream_id")),
			UpstreamName: term("upstream_name"),
			TokenName:    term("token_name"),
			Model:        term("model"),
			ClientIP:     term("client_ip"),
			Search:       term("search"),
			ClientType:   term("client_type"),
		}
		if status := query.Get("status"); status == "2xx" || status == "4xx" ||
			status == "5xx" || status == "none" {
			filter.Status = &status
		}

		var cursor *db.LogCursor
		beforeCreatedAt := strings.TrimSpace(query.Get("before_created_at"))
		beforeID := optionalQueryInt64(query.Get("before_id"))
		if beforeCreatedAt != "" && beforeID != nil {
			cursor = &db.LogCursor{CreatedAt: beforeCreatedAt, ID: *beforeID}
		}

		// 多取一行，不用再查一次总数，就知道后面还有没有。
		items, err := db.ListLogs(r.Context(), state.DB, limit+1, offset, cursor, filter)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		hasMore := int32(len(items)) > limit
		if hasMore {
			items = items[:limit]
		}

		var nextCursor *models.RequestLogCursorOut
		if hasMore && len(items) > 0 {
			last := items[len(items)-1]
			nextCursor = &models.RequestLogCursorOut{CreatedAt: last.CreatedAt, ID: last.ID}
		}

		recentRate, err := db.RecentOneMinuteLogRate(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 在途请求只随最新一页返回，筛选留给控制台做：筛选要看的字段它们都带着，
		// 而且实时流给出它们时本来就没筛过。
		var active []models.ActiveRequestOut
		var activeTotal int
		if cursor == nil && offset == 0 {
			snapshot := state.ActiveRequests.Snapshot()
			active, activeTotal = snapshot.Requests, snapshot.Total
		}

		apperr.WriteJSON(w, http.StatusOK, models.RequestLogPage{
			Items:       items,
			HasMore:     hasMore,
			Active:      active,
			ActiveTotal: activeTotal,
			RecentRPM:   recentRate.RequestCount,
			RecentTPM:   recentRate.TotalTokens,
			NextCursor:  nextCursor,
		})
	}
}

// activePollInterval 是实时流检查在途集合有无变化的间隔。
//
// 版本没变就什么都不发，所以空闲的网关每秒只做一次比较。也不会为了刷新已用时间
// 而重发：控制台拿到起始值后自己往上计。
const activePollInterval = time.Second

// writeActiveRequests 发送在途集合，并返回所发的版本。
func writeActiveRequests(w http.ResponseWriter, flusher http.Flusher,
	state *appstate.State) uint64 {
	snapshot := state.ActiveRequests.Snapshot()
	requests := snapshot.Requests
	if requests == nil {
		requests = []models.ActiveRequestOut{}
	}
	// 列表有长度上限，所以 total 要一起发：并发数看这个计数，不看列表装下了多少行。
	encoded, err := json.Marshal(map[string]any{
		"requests": requests,
		"total":    snapshot.Total,
	})
	if err != nil {
		// 集合里都是普通值，除非程序写错，编码不会失败。真失败了，当成空集合最稳妥。
		encoded = []byte(`{"requests":[],"total":0}`)
	}
	fmt.Fprintf(w, "event: active\ndata: %s\n\n", encoded)
	flusher.Flush()
	return snapshot.Version
}

// AdminStreamLogs 推送已提交到 SQLite 的请求日志（轻量的列表行事件），以及仍
// 在途的请求集合。
//
// 这个接口有意不重放历史行。断线或落后的客户端重新加载普通的分页接口：数据以
// 那里为准，游标分页也因此保持稳定。落后的客户端靠 resync 事件得知自己漏了：
// 它的缓冲放不下、有行因此丢弃时就会发。
//
// 在途请求整个集合一起发，不为单个请求发事件。集合小，存在时间也短；而且每次
// 都是完整快照，请求若在控制台没监听时结束，不会在那里留下一行。
func AdminStreamLogs(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, ok := middleware.AdminAuthFrom(r.Context())
		if !ok {
			apperr.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		flusher, canFlush := w.(http.Flusher)
		if !canFlush {
			apperr.WriteError(w, apperr.Internal("streaming is not supported"))
			return
		}

		subscription := state.LogWriter.Subscribe()
		defer subscription.Close()
		events := subscription.Events()

		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("cache-control", "no-store")
		w.Header().Set("connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		// 控制台一开始是空列表，所以开头的快照无条件发送；之后只有版本变了才
		// 值得发。
		sentActiveVersion := writeActiveRequests(w, flusher, state)
		activePoll := time.NewTicker(activePollInterval)
		defer activePoll.Stop()

		// 以前没有它，落后的控制台列表里缺了行，却看不出来。
		resyncIfMissed := func() {
			if subscription.TakeMissed() {
				fmt.Fprint(w, "event: resync\ndata: {}\n\n")
				flusher.Flush()
			}
		}

		// 凭证轮换会让这条流失效，凭证已撤销的管理员不用等连接断开，就不再收到
		// 实时日志。
		authCheck := time.NewTicker(15 * time.Second)
		defer authCheck.Stop()

		// 速率随每条日志发送，所以以前流量一停，统计窗口早已清空，控制台还一直
		// 显示最后一条日志带来的数字。
		rateRefresh := time.NewTicker(rateRefreshInterval)
		defer rateRefresh.Stop()
		var sentRate db.RecentLogRate

		for {
			select {
			case <-r.Context().Done():
				return

			case <-state.Stopping:
				return

			case event, open := <-events:
				if !open {
					return
				}
				if state.Credentials.Version() != auth.CredentialVersion {
					return
				}
				if event.RecentRPM != nil && event.RecentTPM != nil {
					sentRate = db.RecentLogRate{RequestCount: *event.RecentRPM, TotalTokens: *event.RecentTPM}
				}
				encoded, err := json.Marshal(event)
				if err != nil {
					encoded = fmt.Appendf(nil, `{"log":{"id":%d}}`, event.Log.ID)
				}
				fmt.Fprintf(w, "event: log\nid: %d\ndata: %s\n\n", event.Log.ID, encoded)
				flusher.Flush()
				resyncIfMissed()

				// 日志行提交的这一刻，两边的视图必然对不上：请求在日志写入之前
				// 就离开了在途集合，这里不补发的话，控制台会把它显示两遍，直到
				// 下一次轮询。
				if state.ActiveRequests.Version() != sentActiveVersion {
					sentActiveVersion = writeActiveRequests(w, flusher, state)
				}

			case <-activePoll.C:
				if state.Credentials.Version() != auth.CredentialVersion {
					return
				}
				if state.ActiveRequests.Version() != sentActiveVersion {
					sentActiveVersion = writeActiveRequests(w, flusher, state)
				}
				resyncIfMissed()

			case <-rateRefresh.C:
				ctx, cancel := context.WithTimeout(r.Context(), rateRefreshInterval)
				rate, err := db.RecentOneMinuteLogRate(ctx, state.DB)
				cancel()
				if err == nil && rate != sentRate {
					sentRate = rate
					fmt.Fprintf(w, "event: rate\ndata: {\"recent_rpm\":%d,\"recent_tpm\":%d}\n\n",
						rate.RequestCount, rate.TotalTokens)
					flusher.Flush()
				}

			case <-authCheck.C:
				if state.Credentials.Version() != auth.CredentialVersion {
					return
				}
				// 发一帧注释，免得中间代理关掉空闲的连接。
				fmt.Fprint(w, ": keepalive\n\n")
				flusher.Flush()
			}
		}
	}
}

// analyticsContext 给看板查询限时，就像 LogQueryTimeout 给日志列表限时。计数
// 大多读 stats_hourly，分位数和首尾不满一小时的部分仍要扫 request_logs，期间
// 占用连接池里为数不多的连接，而转发时查令牌、日志写入器写库，也都在等这些连接。
// 表很大又不限时的话，加载一次看板要多久，就占多久。
func analyticsContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), db.LogQueryTimeout)
}

// rateRefreshInterval 是实时流重新读取一分钟速率的间隔：即使没有新日志，速率也
// 会随窗口滑动而变。声明成 var，测试就不必等满这么久。
var rateRefreshInterval = 10 * time.Second

const dashboardDateLayout = "2006-01-02"

// dashboardRangeLayouts 接受单独的日期，或带时分的本地时间。保留日期写法，是
// 因为控制台保存的偏好里存的就是它。
var dashboardRangeLayouts = []string{
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	dashboardDateLayout,
}

// parseDashboardBound 判断取值是不是一整天，上界要不要推到次日零点由此决定。
func parseDashboardBound(value string, zone *time.Location) (time.Time, bool, error) {
	for _, layout := range dashboardRangeLayouts {
		parsed, err := time.ParseInLocation(layout, value, zone)
		if err == nil {
			return parsed, layout == dashboardDateLayout, nil
		}
	}
	return time.Time{}, false, errors.New("unrecognised timestamp")
}

// dashboardZone 读取控制台的 UTC 偏移，即 tz_offset，单位是分钟，UTC 以东为正。
//
// 看板上的日期以管理员的为准："today"、自定义日期和分桶边界都跟随他的浏览器。
// 以前按服务器的时区解读，自定义范围会差出两地的时差，"today" 也一样。调用方不
// 传偏移时，仍用服务器的时区。
func dashboardZone(value string) (*time.Location, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Local, nil
	}
	minutes, err := strconv.Atoi(value)
	if err != nil || minutes < -14*60 || minutes > 14*60 {
		return nil, apperr.BadRequest("tz_offset must be minutes east of UTC, between -840 and 840")
	}
	return time.FixedZone("", minutes*60), nil
}

type dashboardRangeSelection struct {
	Value   string
	Label   string
	Window  db.LogTopWindow
	StartAt string
	EndAt   string
	// OffsetSeconds 是该时区当前的 UTC 偏移，用来对齐分桶。
	OffsetSeconds int64
}

func parseDashboardRange(value, startValue, endValue, fallback string,
	zone *time.Location) (dashboardRangeSelection, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = fallback
	}
	window, ok := db.ParseLogTopWindow(value)
	if !ok {
		return dashboardRangeSelection{}, apperr.BadRequest(
			"range must be one of: today, 1d, 3d, 7d, 30d, all, default, custom")
	}

	now := time.Now().In(zone)
	_, offset := now.Zone()
	selection := dashboardRangeSelection{Value: value, Window: window, OffsetSeconds: int64(offset)}
	switch value {
	case "today":
		selection.Label = "今天"
		midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone)
		selection.StartAt = midnight.UTC().Format(models.TimestampFormat)
	case "1d":
		selection.Label = "最近 24 小时"
	case "3d":
		selection.Label = "最近 3 天"
	case "7d":
		selection.Label = "最近 7 天"
	case "30d":
		selection.Label = "最近 30 天"
	case "all":
		selection.Label = "全部时间"
	case "default":
		selection.Label = "所有窗口"
	case "custom":
		startValue = strings.TrimSpace(startValue)
		endValue = strings.TrimSpace(endValue)
		if startValue == "" || endValue == "" {
			return dashboardRangeSelection{}, apperr.BadRequest(
				"start_date and end_date are required when range is custom")
		}
		// 写的是不是一整天，只有上界在意：起点只写日期就是当天零点，写了具体
		// 时刻就从那一刻算起，两种都直接用。
		startDate, _, startErr := parseDashboardBound(startValue, zone)
		endDate, endIsWholeDay, endErr := parseDashboardBound(endValue, zone)
		if startErr != nil || endErr != nil {
			return dashboardRangeSelection{}, apperr.BadRequest(
				"start_date and end_date must use YYYY-MM-DD or YYYY-MM-DDTHH:MM[:SS]")
		}
		// 只写日期的终点包含那一整天，所以上界（不含）取次日零点；写了具体时刻
		// 就照原样用。
		endBound := endDate
		if endIsWholeDay {
			endBound = endDate.AddDate(0, 0, 1)
		}
		if !startDate.Before(endBound) {
			return dashboardRangeSelection{}, apperr.BadRequest(
				"start_date must be before end_date")
		}
		if endBound.After(startDate.AddDate(0, 0, 366)) {
			return dashboardRangeSelection{}, apperr.BadRequest(
				"custom date range must not exceed 366 days")
		}
		selection.Label = startValue + " 至 " + endValue
		selection.StartAt = startDate.UTC().Format(models.TimestampFormat)
		selection.EndAt = endBound.UTC().Format(models.TimestampFormat)
	}
	return selection, nil
}

// AdminTokenUsageStats 返回看板所选时间范围内的 token 用量。
func AdminTokenUsageStats(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		zone, err := dashboardZone(query.Get("tz_offset"))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		selection, err := parseDashboardRange(
			query.Get("range"), query.Get("start_date"), query.Get("end_date"), "default", zone)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		// 从 stats_hourly 取五个窗口，每个几毫秒。"today" 从管理员当地的零点算起。
		ctx, cancel := analyticsContext(r)
		defer cancel()
		now := time.Now().In(zone)
		midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone)
		stats, err := db.TokenUsageWindows(ctx, state.DB, midnight.UTC().Format(models.TimestampFormat))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if selection.Value == "default" {
			apperr.WriteJSON(w, http.StatusOK, stats)
			return
		}

		// 选定范围的结果放在 today 里，控制台就从那里读。
		usage, err := db.QueryTokenUsage(ctx, state.DB, selection.Window,
			selection.StartAt, selection.EndAt)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		stats.Today = usage
		stats.Range = selection.Value
		stats.RangeLabel = selection.Label
		apperr.WriteJSON(w, http.StatusOK, stats)
	}
}

// AdminLogOverview 返回看板在所选时间范围内的汇总：请求总数和错误总数、各状态
// 分档的计数、耗时统计，以及按时间分桶的耗时序列。看板的 KPI 卡片和图表直接读
// 它，不再由前端拿碰巧加载到的日志自己算。
func AdminLogOverview(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		zone, err := dashboardZone(query.Get("tz_offset"))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		selection, err := parseDashboardRange(
			query.Get("range"), query.Get("start_date"), query.Get("end_date"), "today", zone)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}

		ctx, cancel := analyticsContext(r)
		defer cancel()
		overview, err := db.LogOverview(ctx, state.DB,
			selection.Window, selection.StartAt, selection.EndAt, selection.OffsetSeconds)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		overview.Range = selection.Value
		overview.RangeLabel = selection.Label
		apperr.WriteJSON(w, http.StatusOK, overview)
	}
}

// dailyUsageDays 是日历往回覆盖的天数：53 周，与今天是周几无关。
const dailyUsageDays = 53 * 7

type dailyUsageResponse struct {
	// Today 是控制台所在时区的日期，日历到这一天为止。
	Today string             `json:"today"`
	Days  []db.DailyUsageOut `json:"days"`
}

// AdminDailyUsage 返回控制台最近 53 周每天的合计。数据来自 usage_hourly，日志
// 过了保留期清理掉，也不会让它变少。
//
// 日期和看板其他部分一样按 tz_offset 划分，整段时间都用这一个偏移：实行夏令时的
// 时区，另外半年的日界会差一小时。
func AdminDailyUsage(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		zone, err := dashboardZone(r.URL.Query().Get("tz_offset"))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		now := time.Now().In(zone)
		_, offset := now.Zone()
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone)
		since := today.AddDate(0, 0, 1-dailyUsageDays)

		ctx, cancel := analyticsContext(r)
		defer cancel()
		days, err := db.DailyUsage(ctx, state.DB, since.Unix(), int64(offset))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, dailyUsageResponse{
			Today: today.Format(dashboardDateLayout),
			Days:  days,
		})
	}
}

func AdminLogOptions(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		options, err := db.RecentLogOptions(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, options)
	}
}

type logClientTypesResponse struct {
	ClientTypes []string `json:"client_types"`
}

// AdminListLogClientTypes 列出日志里出现过的客户端类型，供日志页的客户端筛选
// 使用。导入的历史里有本版本认不出的类型，例如 axonhub，写死的清单选不到它们。
func AdminListLogClientTypes(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		types, err := db.LogClientTypes(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, logClientTypesResponse{ClientTypes: types})
	}
}

// AdminTopLogStats 返回某个时间窗口内模型和渠道的排行。
func AdminTopLogStats(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		zone, err := dashboardZone(query.Get("tz_offset"))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		selection, err := parseDashboardRange(
			query.Get("window"), query.Get("start_date"), query.Get("end_date"), "today", zone)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		limit := clampInt64(queryInt64(query.Get("limit"), 10), 1, 20)

		ctx, cancel := analyticsContext(r)
		defer cancel()
		stats, err := db.TopLogStatsRange(ctx, state.DB, selection.Window,
			selection.StartAt, selection.EndAt, limit)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, stats)
	}
}

// AdminListLogAttempts 列出一条日志所属请求的各次尝试，不带载荷，控制台因此能以
// 很小的开销显示整条尝试链。
func AdminListLogAttempts(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		attempts, err := db.LogAttempts(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, map[string]any{"items": attempts})
	}
}

// AdminGetLogDetail 返回一条日志及其记录下来的载荷。
func AdminGetLogDetail(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		detail, found, err := db.GetLogDetail(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("request log not found"))
			return
		}
		apperr.WriteJSON(w, http.StatusOK, detail)
	}
}

// AdminGetLogSnapshot 返回某条日志记录下来的一份载荷，从没存过的返回 null。
func AdminGetLogSnapshot(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		field, ok := db.ParseLogSnapshotField(chi.URLParam(r, "field"))
		if !ok {
			apperr.WriteError(w, apperr.BadRequest("unknown snapshot field"))
			return
		}
		snapshot, found, err := db.GetLogSnapshot(r.Context(), state.DB, id, field)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("request log not found"))
			return
		}
		if snapshot == nil {
			snapshot = json.RawMessage("null")
		}
		apperr.WriteJSON(w, http.StatusOK, snapshot)
	}
}

// AdminUpstreamHealthHistory 返回各渠道最近若干小时（默认 24）每小时的成功率和
// 耗时，供渠道卡片上的小型健康趋势图使用。
func AdminUpstreamHealthHistory(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hours := clampInt64(queryInt64(r.URL.Query().Get("hours"), 24), 1, 24*7)
		zone, err := dashboardZone(r.URL.Query().Get("tz_offset"))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		_, offset := time.Now().In(zone).Zone()
		ctx, cancel := analyticsContext(r)
		defer cancel()
		health, err := db.UpstreamHealthHistory(ctx, state.DB, hours, int64(offset))
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, map[string]any{
			"hours":   hours,
			"entries": health,
		})
	}
}

func queryInt32(value string, fallback int32) int32 {
	parsed, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return fallback
	}
	return int32(parsed)
}

func queryInt64(value string, fallback int64) int64 {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func optionalQueryInt64(value string) *int64 {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil
	}
	return &parsed
}

// boundedQueryString 去掉查询参数首尾的空白并限制长度，用于长度会直接影响查询
// 开销的值。
func boundedQueryString(value string, maxChars int) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if utf8.RuneCountInString(trimmed) > maxChars {
		trimmed = truncateRunes(trimmed, maxChars)
	}
	return &trimmed
}

func clampInt32(value, low, high int32) int32 { return min(max(value, low), high) }

func clampInt64(value, low, high int64) int64 { return min(max(value, low), high) }

// upstreamSparklinePoint 是一个 30 分钟的请求数分桶。
type upstreamSparklinePoint struct {
	Bucket string `json:"bucket"`
	Count  int64  `json:"count"`
}

// upstreamChannelStats 是批量统计响应里单个渠道的那部分。
type upstreamChannelStats struct {
	Sparkline      []upstreamSparklinePoint `json:"sparkline"`
	TotalRequests  int64                    `json:"totalRequests"`
	CacheHitRate   float64                  `json:"cacheHitRate"`
	AvgTokensPer1M float64                  `json:"avgTokensPer1M"`
}

// AdminGetUpstreamsStats 用一次响应返回所有渠道的卡片统计，以渠道 id 为键。它
// 代替了卡片视图以前逐个渠道请求的接口：有 N 个渠道时，控制台的统计缓存每过期
// 一次，就会同时发起 N 次 HTTP 往返和 4N 条查询。
func AdminGetUpstreamsStats(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		stats := map[string]*upstreamChannelStats{}
		channel := func(id int64) *upstreamChannelStats {
			key := strconv.FormatInt(id, 10)
			entry, ok := stats[key]
			if !ok {
				entry = &upstreamChannelStats{Sparkline: []upstreamSparklinePoint{}}
				stats[key] = entry
			}
			return entry
		}

		// 最近 6 小时的迷你图：每 30 分钟一个桶，按渠道分组。
		sixHoursAgo := time.Now().Add(-6 * time.Hour)
		ctx, cancel := analyticsContext(r)
		defer cancel()
		rows, err := state.DB.QueryContext(ctx, `
			SELECT
				upstream_id,
				strftime('%Y-%m-%d %H:%M:00', created_at,
					'-' || (strftime('%M', created_at) % 30) || ' minutes') AS bucket,
				COUNT(*) AS count
			FROM request_logs
			WHERE upstream_id IS NOT NULL AND created_at >= datetime(?, 'unixepoch')
			GROUP BY upstream_id, bucket
			ORDER BY upstream_id, bucket ASC
		`, sixHoursAgo.Unix())
		if err != nil {
			apperr.WriteError(w, apperr.Internal("failed to fetch sparkline data"))
			return
		}
		defer rows.Close()
		for rows.Next() {
			var upstreamID int64
			var point upstreamSparklinePoint
			if err := rows.Scan(&upstreamID, &point.Bucket, &point.Count); err != nil {
				apperr.WriteError(w, apperr.Internal("failed to scan sparkline row"))
				return
			}
			entry := channel(upstreamID)
			entry.Sparkline = append(entry.Sparkline, point)
		}
		if err := rows.Err(); err != nil {
			apperr.WriteError(w, apperr.Internal("failed to read sparkline data"))
			return
		}

		// 各渠道的历史累计：请求数、按 prompt token 算的缓存命中率，以及每千次
		// 请求的平均 token 数（当作成本的近似指标，本项目不存任何价格数据）。
		totals, err := db.ChannelTotals(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, apperr.Internal("failed to fetch channel totals"))
			return
		}
		for _, total := range totals {
			entry := channel(total.UpstreamID)
			entry.TotalRequests = total.Attempts
			if total.PromptTokens > 0 {
				entry.CacheHitRate = float64(total.PromptCachedTokens) / float64(total.PromptTokens) * 100
			}
			if total.Attempts > 0 {
				entry.AvgTokensPer1M = float64(total.TotalTokens) / float64(total.Attempts) * 1000
			}
		}

		apperr.WriteJSON(w, http.StatusOK, map[string]any{"stats": stats})
	}
}
