package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// probeCredential 是控制台探测用来鉴权的凭证，并带上它是哪把 Key，供探测的
// 日志行使用：渠道没有 Key 时为 0 和 ""。
type probeCredential struct {
	apiKey  *string
	keyID   int64
	keyName string
}

func credentialOf(key models.UpstreamKey) probeCredential {
	return probeCredential{apiKey: &key.APIKey, keyID: key.ID, keyName: key.Name}
}

// probeKey 是控制台探测渠道时用来鉴权的 Key：指定了 id 就用那一把，停用的也行；
// 否则用第一把启用的。Key 全部停用的渠道没有可用的 Key，这时拒绝探测，不会不带
// 凭证就发出去。
func probeKey(ctx context.Context, database *sql.DB, row *models.UpstreamRow,
	keyID int64) (probeCredential, error) {
	if keyID != 0 {
		key, ok, err := db.GetUpstreamKey(ctx, database, row.ID, keyID)
		if err != nil {
			return probeCredential{}, err
		}
		if !ok {
			return probeCredential{}, apperr.NotFound(fmt.Sprintf("key %d not found on this channel", keyID))
		}
		return credentialOf(key), nil
	}

	// 没有 Key：渠道靠自己配置的请求头鉴权。
	if row.KeyCount == 0 {
		return probeCredential{apiKey: row.APIKey}, nil
	}
	key, ok, err := db.FirstEnabledUpstreamKey(ctx, database, row.ID)
	if err != nil {
		return probeCredential{}, err
	}
	if !ok {
		return probeCredential{}, apperr.BadRequest("the channel has no enabled key")
	}
	return credentialOf(key), nil
}

// balanceCredentials 是查余额要逐一读取的 Key，即所有启用的，按 id 排序：每把都
// 可能是一个独立账户。没有 Key 的渠道只查一次，靠它的请求头鉴权。
func balanceCredentials(ctx context.Context, database *sql.DB,
	row *models.UpstreamRow) ([]probeCredential, error) {
	if row.KeyCount == 0 {
		return []probeCredential{{apiKey: row.APIKey}}, nil
	}

	keys, err := db.ListUpstreamKeyValues(ctx, database, row.ID)
	if err != nil {
		return nil, err
	}
	credentials := []probeCredential{}
	for _, key := range keys {
		if key.Enabled {
			credentials = append(credentials, credentialOf(key))
		}
	}
	if len(credentials) == 0 {
		return nil, apperr.BadRequest("the channel has no enabled key")
	}
	return credentials, nil
}

// upstreamKeysOut 列出渠道各把 Key 的名称和状态，以及还要冷却多久。
func upstreamKeysOut(ctx context.Context, state *appstate.State, upstreamID int64) ([]models.UpstreamKeyOut, error) {
	keys, err := db.ListUpstreamKeys(ctx, state.DB, upstreamID)
	if err != nil {
		return nil, err
	}
	for i := range keys {
		keys[i].CoolingSeconds = int64(state.Keys.Remaining(keys[i].ID).Seconds())
	}
	return keys, nil
}

// AdminRevealUpstreamKey 以明文交出渠道的一把 Key；除了导出，Key 只能从这里离开
// 服务器。不带 key_id 时取第一把。每交出一把都会记日志。
func AdminRevealUpstreamKey(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var keyID int64
		if raw := r.URL.Query().Get("key_id"); raw != "" {
			if keyID, err = strconv.ParseInt(raw, 10, 64); err != nil || keyID < 0 {
				apperr.WriteError(w, apperr.BadRequest("key_id must be a key's id"))
				return
			}
		}

		row, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}
		key, ok, err := db.GetUpstreamKey(r.Context(), state.DB, id, keyID)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !ok {
			apperr.WriteError(w, apperr.NotFound("key not found on this channel"))
			return
		}

		slog.Info("handed out a channel key", "upstream", row.Name, "key_id", key.ID,
			"key_name", key.Name, "client", clientIP(r))
		apperr.WriteJSON(w, http.StatusOK, models.UpstreamCredentialOut{
			BaseURL: row.BaseURL, APIKey: key.APIKey, KeyID: key.ID, KeyName: key.Name,
		})
	}
}
