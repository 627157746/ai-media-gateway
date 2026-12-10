package mcpserver

import (
	"ai-media-gateway/internal/media"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Only these gateway-generated names may be downloaded or removed by the janitor.
var audioName = regexp.MustCompile(`^[A-Z2-7]{26}\.([a-z0-9][a-z0-9.+_-]{0,80})$`)
var partialName = regexp.MustCompile(`^\.partial-[0-9]+$`)

func audioDir(dbPath string) string { return filepath.Join(filepath.Dir(dbPath), "mcp-audio") }

type audioFiles struct {
	dir     string
	publish sync.Mutex
}

type writeFunc func([]byte) (int, error)

func (fn writeFunc) Write(p []byte) (int, error) { return fn(p) }

func (a *audioFiles) save(ctx context.Context, api http.Handler, in speechInput) (string, error) {
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	sink := writeFunc(func(p []byte) (int, error) {
		if f == nil {
			if err := os.MkdirAll(a.dir, 0700); err != nil {
				return 0, err
			}
			var err error
			f, err = os.CreateTemp(a.dir, ".partial-*")
			if err != nil {
				return 0, err
			}
		}
		return f.Write(p)
	})
	ctx = context.WithValue(ctx, media.SpeechURLMode{}, true)
	res, err := callTo(ctx, api, http.MethodPost, "/v1/audio/speech", in, sink)
	if err != nil {
		return "", err
	}
	if res.status == http.StatusNoContent {
		raw := res.header.Get("Location")
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
			return "", errors.New("invalid upstream speech URL")
		}
		return raw, nil
	}
	ct, _, err := mime.ParseMediaType(res.header.Get("Content-Type"))
	id := rand.Text() + "." + strings.TrimPrefix(ct, "audio/")
	if err != nil || !strings.HasPrefix(ct, "audio/") || !audioName.MatchString(id) || res.written == 0 {
		return "", errors.New("media gateway returned invalid audio data")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	a.publish.Lock()
	defer a.publish.Unlock()
	// Keep the previous capacity bound for published audio, including after restart.
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return "", err
	}
	size, count := int64(res.written), 1
	for _, entry := range entries {
		if !audioName.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		size += info.Size()
		count++
	}
	if size > maxCachedMediaBytes || count > maxCachedItems {
		return "", errors.New("MCP audio disk cache is full")
	}
	now := time.Now()
	if err := os.Chtimes(f.Name(), now, now); err != nil {
		return "", err
	}
	if err := os.Rename(f.Name(), filepath.Join(a.dir, id)); err != nil {
		return "", err
	}
	return audioDownloadPrefix + id, nil
}

func (a *audioFiles) serve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	match := audioName.FindStringSubmatch(id)
	if match == nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(a.dir, id))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !info.ModTime().Add(mediaLinkTTL).After(time.Now()) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/"+match[1])
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func pruneAudio(dir string, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failure error
	for _, e := range entries {
		if !e.Type().IsRegular() || (!audioName.MatchString(e.Name()) && !partialName.MatchString(e.Name())) {
			continue
		}
		info, err := e.Info()
		if err == nil && !info.ModTime().Add(mediaLinkTTL).After(now) {
			err = os.Remove(filepath.Join(dir, e.Name()))
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failure = errors.Join(failure, err)
		}
	}
	return failure
}

// CleanAudioFiles removes expired files at startup and each minute until shutdown.
func CleanAudioFiles(ctx context.Context, dbPath string) {
	dir := audioDir(dbPath)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if err := pruneAudio(dir, time.Now()); err != nil {
			slog.Warn("prune MCP audio", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
