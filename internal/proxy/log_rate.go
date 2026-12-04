package proxy

import (
	"context"
	"database/sql"
	"time"

	"github.com/liguangsheng/wildtoken/internal/db"
)

type logRateWindow struct {
	at      int64
	buckets map[int64]db.RecentLogRate
}

func (w *logRateWindow) advance(ctx context.Context, database *sql.DB, now int64,
	records []persistedLogRecord) (db.RecentLogRate, error) {
	cutoff := now - 60
	if w.buckets == nil || now < w.at {
		// The current batch has committed, so the seed already counts it.
		var err error
		w.buckets, err = db.RecentLogRateBuckets(ctx, database, time.Unix(cutoff, 0))
		if err != nil {
			return db.RecentLogRate{}, err
		}
	} else {
		for second := range w.buckets {
			if second < cutoff {
				delete(w.buckets, second)
			}
		}
		for _, record := range records {
			status := record.event.Log.StatusCode
			if record.second < cutoff || status == nil || *status < 200 || *status >= 300 {
				continue
			}
			bucket := w.buckets[record.second]
			bucket.RequestCount++
			if used := record.event.Log.TotalTokens; used != nil {
				bucket.TotalTokens += int64(*used)
			}
			w.buckets[record.second] = bucket
		}
	}
	w.at = now
	var rate db.RecentLogRate
	for _, bucket := range w.buckets {
		rate.RequestCount += bucket.RequestCount
		rate.TotalTokens += bucket.TotalTokens
	}
	return rate, nil
}
