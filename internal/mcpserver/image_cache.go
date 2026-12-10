package mcpserver

import (
	"bytes"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"time"
)

const (
	audioDownloadPrefix = "/mcp/audio/"
	imageDownloadPrefix = "/mcp/images/"
	mediaLinkTTL        = 15 * time.Minute
	maxCachedMediaBytes = 64 << 20
	maxCachedItems      = 1024
)

// ImageDownloadRoute 是 MCP 内嵌图片转换后使用的下载路由。
const ImageDownloadRoute = "GET " + imageDownloadPrefix + "{id}"

// AudioDownloadRoute serves cached MCP speech via short-lived random links without authentication.
const AudioDownloadRoute = "GET " + audioDownloadPrefix + "{id}"

type cachedMedia struct {
	data      []byte
	mimeType  string
	expiresAt time.Time
}

type mediaCache struct {
	mu    sync.Mutex
	items map[string]cachedMedia
	bytes int
}

// put 检查整个批次是否有足够空间，再创建下载地址。
func (c *mediaCache) put(prefix string, images []cachedMedia, now time.Time) ([]string, error) {
	if len(images) == 0 {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, image := range c.items {
		if !image.expiresAt.After(now) {
			delete(c.items, id)
			c.bytes -= len(image.data)
		}
	}
	size := 0
	for _, image := range images {
		size += len(image.data)
	}
	if len(c.items)+len(images) > maxCachedItems || size > maxCachedMediaBytes-c.bytes {
		return nil, errors.New("MCP media cache is full; available downloads remain valid until they expire")
	}
	paths := make([]string, 0, len(images))
	for _, image := range images {
		id := prefix + rand.Text()
		image.expiresAt = now.Add(mediaLinkTTL)
		c.items[id] = image
		paths = append(paths, id)
	}
	c.bytes += size
	return paths, nil
}

func (c *mediaCache) serve(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Path
	c.mu.Lock()
	image, ok := c.items[id]
	if ok && !image.expiresAt.After(time.Now()) {
		delete(c.items, id)
		c.bytes -= len(image.data)
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", image.mimeType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(image.data))
}
