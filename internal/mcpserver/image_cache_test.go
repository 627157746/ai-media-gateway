package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestImageCacheExpiration(t *testing.T) {
	cache := imageCache{images: make(map[string]cachedImage)}
	image := cachedImage{data: []byte("test image bytes"), mimeType: "image/png"}
	paths, err := cache.put([]cachedImage{image}, time.Now().Add(-imageLinkTTL))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, paths[0], nil)
	req.SetPathValue("id", strings.TrimPrefix(paths[0], imageDownloadPrefix))
	res := httptest.NewRecorder()
	cache.serve(res, req)
	if res.Code != http.StatusNotFound || cache.bytes != 0 || len(cache.images) != 0 {
		t.Fatalf("过期后状态为 %d，缓存剩余 %d 字节、%d 个条目", res.Code, cache.bytes, len(cache.images))
	}
}

func TestImageCacheLeavesExistingLinksOnFull(t *testing.T) {
	cache := imageCache{images: make(map[string]cachedImage)}
	now := time.Now()
	batch := make([]cachedImage, maxCachedImages)
	for i := range batch {
		batch[i] = cachedImage{data: []byte{42}, mimeType: "image/png"}
	}
	paths, err := cache.put(batch, now)
	if err != nil || len(paths) != maxCachedImages {
		t.Fatalf("写入首批缓存: %d 条, %v", len(paths), err)
	}
	if full, err := cache.put(batch[:1], now); err == nil || len(full) != 0 {
		t.Fatalf("缓存已满仍写入了图片: %v, %v", full, err)
	}
	if cache.bytes != maxCachedImages || len(cache.images) != maxCachedImages {
		t.Fatal("缓存已满时修改了现有条目")
	}
	if fresh, err := cache.put(batch[:1], now.Add(imageLinkTTL)); err != nil || len(fresh) != 1 || len(cache.images) != 1 {
		t.Fatalf("过期条目未释放容量: %v, %v", fresh, err)
	}
}
