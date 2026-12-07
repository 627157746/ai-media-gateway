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
	imageDownloadPrefix = "/mcp/images/"
	imageLinkTTL        = 15 * time.Minute
	maxCachedImageBytes = 64 << 20
	maxCachedImages     = 1024
)

// ImageDownloadRoute 是 MCP 内嵌图片转换后使用的下载路由。
const ImageDownloadRoute = "GET " + imageDownloadPrefix + "{id}"

type cachedImage struct {
	data      []byte
	mimeType  string
	expiresAt time.Time
}

type imageCache struct {
	mu     sync.Mutex
	images map[string]cachedImage
	bytes  int
}

// put 检查整个批次是否有足够空间，再创建下载地址。
func (c *imageCache) put(images []cachedImage, now time.Time) ([]string, error) {
	if len(images) == 0 {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, image := range c.images {
		if !image.expiresAt.After(now) {
			delete(c.images, id)
			c.bytes -= len(image.data)
		}
	}
	size := 0
	for _, image := range images {
		size += len(image.data)
	}
	if len(c.images)+len(images) > maxCachedImages || size > maxCachedImageBytes-c.bytes {
		return nil, errors.New("MCP image cache is full; available downloads remain valid until they expire")
	}
	paths := make([]string, 0, len(images))
	for _, image := range images {
		id := rand.Text()
		image.expiresAt = now.Add(imageLinkTTL)
		c.images[id] = image
		paths = append(paths, imageDownloadPrefix+id)
	}
	c.bytes += size
	return paths, nil
}

func (c *imageCache) serve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c.mu.Lock()
	image, ok := c.images[id]
	if ok && !image.expiresAt.After(time.Now()) {
		delete(c.images, id)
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
