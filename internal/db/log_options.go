package db

import (
	"context"
	"database/sql"
	"strings"
	"unicode/utf8"

	"github.com/liguangsheng/wildtoken/internal/apperr"
)

type LogOptions struct {
	UpstreamNames []string `json:"upstream_names"`
	TokenNames    []string `json:"token_names"`
	Models        []string `json:"models"`
	ClientIPs     []string `json:"client_ips"`
}

// 候选只取最近的记录，避免每次打开日志页都扫全表。手输仍查全部日志。
func RecentLogOptions(ctx context.Context, database *sql.DB) (LogOptions, error) {
	ctx, cancel := context.WithTimeout(ctx, LogQueryTimeout)
	defer cancel()

	rows, err := database.QueryContext(ctx, `SELECT upstream_name, downstream_token_name,
        model, request_model, upstream_model, client_ip FROM request_logs
        ORDER BY created_at DESC, id DESC LIMIT 2000`)
	if err != nil {
		return LogOptions{}, apperr.Database(err)
	}
	defer rows.Close()

	options := LogOptions{UpstreamNames: []string{}, TokenNames: []string{}, Models: []string{}, ClientIPs: []string{}}
	channels := collectLogValues(&options.UpstreamNames)
	tokens := collectLogValues(&options.TokenNames)
	models := collectLogValues(&options.Models)
	ips := collectLogValues(&options.ClientIPs)
	for rows.Next() {
		var channel, token, model, requested, upstream, ip sql.NullString
		if err := rows.Scan(&channel, &token, &model, &requested, &upstream, &ip); err != nil {
			return LogOptions{}, apperr.Database(err)
		}
		channels(channel.String)
		tokens(token.String)
		models(requested.String)
		models(upstream.String)
		models(model.String)
		ips(ip.String)
	}
	if err := rows.Err(); err != nil {
		return LogOptions{}, apperr.Database(err)
	}
	return options, nil
}

func collectLogValues(values *[]string) func(string) {
	seen := make(map[string]bool)
	return func(value string) {
		value = strings.TrimSpace(value)
		if value == "" || len(*values) >= 100 || seen[value] || utf8.RuneCountInString(value) > 200 {
			return
		}
		seen[value] = true
		*values = append(*values, value)
	}
}
