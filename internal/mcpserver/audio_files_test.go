package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-media-gateway/internal/media"
)

func TestNativeSpeechSkipsDisk(t *testing.T) {
	a := audioFiles{dir: filepath.Join(t.TempDir(), "unused")}
	const want = "https://cdn.example.org/test?signature=raw%2Fsig"
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !media.PreferSpeechURL(r.Context()) {
			t.Fatal("missing URL preference")
		}
		w.Header().Set("Location", want)
		w.WriteHeader(http.StatusNoContent)
	})
	got, err := a.save(context.Background(), api, speechInput{})
	if err != nil || got != want {
		t.Fatalf("%q: %v", got, err)
	}
	if _, err = os.Stat(a.dir); !os.IsNotExist(err) {
		t.Fatalf("native URL touched disk: %v", err)
	}
}

func TestDiskSpeechExpiryAndSweep(t *testing.T) {
	a := audioFiles{dir: t.TempDir()}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write([]byte("original"))
	})
	path, err := a.save(context.Background(), api, speechInput{})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimPrefix(path, audioDownloadPrefix)
	f := filepath.Join(a.dir, id)
	fresh := audioFiles{dir: a.dir}
	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		fresh.serve(rec, req)
		return rec
	}
	if rec := get(); rec.Code != 200 || rec.Body.String() != "original" {
		t.Fatalf("fresh handler: %d %s", rec.Code, rec.Body.String())
	}
	if err := pruneAudio(a.dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-mediaLinkTTL)
	if err := os.Chtimes(f, expired, expired); err != nil {
		t.Fatal(err)
	}
	if rec := get(); rec.Code != 404 {
		t.Fatal(rec.Code)
	}
	if err := pruneAudio(a.dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatalf("file not removed: %v", err)
	}
}
