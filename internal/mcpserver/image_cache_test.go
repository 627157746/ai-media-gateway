package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestImageCacheExpiration(t *testing.T) {
	cache := mediaCache{items: make(map[string]cachedMedia)}
	image := cachedMedia{data: []byte("test image bytes"), mimeType: "image/png"}
	paths, err := cache.put(imageDownloadPrefix, []cachedMedia{image}, time.Now().Add(-mediaLinkTTL))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, paths[0], nil)
	res := httptest.NewRecorder()
	cache.serve(res, req)
	if res.Code != http.StatusNotFound || cache.bytes != 0 || len(cache.items) != 0 {
		t.Fatalf("过期后状态为 %d，缓存剩余 %d 字节、%d 个条目", res.Code, cache.bytes, len(cache.items))
	}
}

func TestImageCacheLeavesExistingLinksOnFull(t *testing.T) {
	cache := mediaCache{items: make(map[string]cachedMedia)}
	now := time.Now()
	batch := make([]cachedMedia, maxCachedItems)
	for i := range batch {
		batch[i] = cachedMedia{data: []byte{42}, mimeType: "image/png"}
	}
	paths, err := cache.put(imageDownloadPrefix, batch, now)
	if err != nil || len(paths) != maxCachedItems {
		t.Fatalf("写入首批缓存: %d 条, %v", len(paths), err)
	}
	if full, err := cache.put(imageDownloadPrefix, batch[:1], now); err == nil || len(full) != 0 {
		t.Fatalf("缓存已满仍写入了图片: %v, %v", full, err)
	}
	if cache.bytes != maxCachedItems || len(cache.items) != maxCachedItems {
		t.Fatal("缓存已满时修改了现有条目")
	}
	if fresh, err := cache.put(imageDownloadPrefix, batch[:1], now.Add(mediaLinkTTL)); err != nil || len(fresh) != 1 || len(cache.items) != 1 {
		t.Fatalf("过期条目未释放容量: %v, %v", fresh, err)
	}
}
