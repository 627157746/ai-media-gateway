package mcpserver

import (
	"ai-media-gateway/internal/provider"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const channelPath = "/mcp/channel-media/"
const ChannelMediaRoute = "GET " + channelPath + "{id}"

type relayKey struct{}
type channelAsset struct {
	raw, family string
	until       time.Time
}
type channelRelay struct {
	public *url.URL
	mu     sync.Mutex
	assets map[string]channelAsset
	client *http.Client
}

func newChannelRelay(public string) *channelRelay {
	r := &channelRelay{assets: make(map[string]channelAsset), client: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if public != "" {
		r.public, _ = url.Parse(public)
	}
	return r
}

// A prefix is an explicit admin grant for a separate file service (including LAN DNS).
func matchesSource(u *url.URL, source *provider.ChannelSource) bool {
	if source == nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	ip = ip.Unmap()
	base, err := url.Parse(source.BaseURL)
	if err == nil && base.Scheme == u.Scheme && strings.EqualFold(base.Host, u.Host) && (ip.IsPrivate() || ip.IsLoopback() || strings.EqualFold(u.Hostname(), "localhost")) {
		return true
	}
	p, err := url.Parse(source.MediaPrefix)
	return err == nil && p.Scheme == u.Scheme && strings.EqualFold(p.Host, u.Host) && p.User == nil && p.RawQuery == "" && p.Fragment == "" && len(p.Path) > 1 && strings.HasSuffix(p.Path, "/") && strings.HasPrefix(u.Path, p.Path)
}

func channelLink(ctx context.Context, u *url.URL, raw, family string) (string, error) {
	r, _ := ctx.Value(relayKey{}).(*channelRelay)
	if r == nil {
		return raw, nil
	}
	if matchesSource(u, provider.GetChannelSource(ctx)) {
		// Only ordinary generated file paths may be fetched. No nested escapes or traversal.
		if u.User != nil || strings.ContainsAny(u.Path, "%\\") || strings.Contains(u.EscapedPath(), "%") {
			return "", errors.New("invalid channel media path")
		}
		for _, part := range strings.Split(u.Path, "/") {
			if part == "." || part == ".." {
				return "", errors.New("invalid channel media path")
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		now := time.Now()
		for id, a := range r.assets {
			if !a.until.After(now) {
				delete(r.assets, id)
			}
		}
		if len(r.assets) >= maxCachedItems {
			return "", errors.New("channel download link limit reached")
		}
		id := rand.Text()
		r.assets[id] = channelAsset{raw, family, now.Add(mediaLinkTTL)}
		return r.public.String() + channelPath + id, nil
	}
	return raw, nil
}

func (r *channelRelay) serve(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id")
	r.mu.Lock()
	a, ok := r.assets[id]
	if ok && !a.until.After(time.Now()) {
		delete(r.assets, id)
		ok = false
	}
	r.mu.Unlock()
	if !ok {
		http.NotFound(w, req)
		return
	}
	up, err := http.NewRequestWithContext(req.Context(), req.Method, a.raw, nil)
	if err != nil {
		http.Error(w, "invalid media link", 502)
		return
	}
	if v := req.Header.Get("Range"); v != "" {
		up.Header.Set("Range", v)
	}
	res, err := r.client.Do(up)
	if err != nil {
		http.Error(w, "media channel unavailable", 502)
		return
	}
	defer res.Body.Close()
	ct, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != 200 && res.StatusCode != 206 || !strings.HasPrefix(ct, a.family) || ct == "image/svg+xml" {
		http.Error(w, "invalid media channel response", 502)
		return
	}
	for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := res.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(res.StatusCode)
	if req.Method != "HEAD" {
		io.Copy(w, res.Body)
	}
}
