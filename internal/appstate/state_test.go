package appstate

import (
	"encoding/json"
	"testing"
)

// 失效之前加载的列表，早于引起失效的那次写入。照样存进缓存，就会一直留到下次写入。
func TestAListLoadedBeforeAnInvalidationIsNotCached(t *testing.T) {
	cache := NewModelsListCache()

	revision := cache.Revision()
	cache.Invalidate()
	cache.Set(1, json.RawMessage(`{"stale":true}`), revision)
	if cache.Get(1) != nil {
		t.Error("a list loaded before the invalidation was cached")
	}

	cache.Set(1, json.RawMessage(`{"fresh":true}`), cache.Revision())
	if cache.Get(1) == nil {
		t.Error("a current list was not cached")
	}
}
