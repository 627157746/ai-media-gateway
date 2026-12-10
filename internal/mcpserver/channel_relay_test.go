package mcpserver

import (
	"ai-media-gateway/internal/provider"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMatchSuccessfulChannelOnly(t *testing.T) {
	ctx := provider.WithChannelSource(context.Background())
	c := provider.Call{Provider: provider.ProviderConfig{BaseURL: "http://192.168.1.5:3002", Options: []byte(`{"media_url_prefix":"http://files.lan:8000/results/"}`)}, Account: provider.AccountConfig{BaseURL: "http://10.2.3.4:8080/v1"}}
	c.RecordChannelSource(ctx)
	for raw, want := range map[string]bool{"http://10.2.3.4:8080/result.wav": true, "http://10.2.3.4:8081/result.wav": false, "http://192.168.1.5:3002/a.png": false, "http://files.lan:8000/results/song.mp3": true, "http://files.lan:8000/admin/song.mp3": false, "https://cdn.example/img.png": false} {
		u, _ := url.Parse(raw)
		if got := matchesSource(u, provider.GetChannelSource(ctx)); got != want {
			t.Errorf("%s: got %t, want %t", raw, got, want)
		}
	}
	c = provider.Call{Provider: provider.ProviderConfig{BaseURL: "https://cdn.example"}}
	c.RecordChannelSource(ctx)
	u, _ := url.Parse("https://cdn.example/img.png")
	if matchesSource(u, provider.GetChannelSource(ctx)) {
		t.Fatal("public same-origin CDN must remain direct")
	}
}

func TestChannelLinkByEntry(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/images/a.png?sig=1" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected upstream request")
		}
		w.Header().Set("Content-Type", "image/png")
		io.WriteString(w, "png bytes")
	}))
	defer s.Close()
	relay := newChannelRelay("https://public.example")
	lan := provider.WithChannelSource(context.Background())
	c := provider.Call{Provider: provider.ProviderConfig{BaseURL: s.URL + "/v1"}}
	c.RecordChannelSource(lan)
	pub := context.WithValue(lan, relayKey{}, relay)
	raw := s.URL + "/images/a.png?sig=1"
	u, _ := url.Parse(raw)
	if got, e := channelLink(lan, u, raw, "image/"); e != nil || got != raw {
		t.Fatal(got, e)
	}
	cdn, _ := url.Parse("https://cdn.example/images/a.png")
	if got, e := channelLink(pub, cdn, cdn.String(), "image/"); e != nil || got != cdn.String() {
		t.Fatal(got, e)
	}
	got, e := channelLink(pub, u, raw, "image/")
	if e != nil || !strings.HasPrefix(got, "https://public.example/mcp/channel-media/") {
		t.Fatal(got, e)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(ChannelMediaRoute, relay.serve)
	req := httptest.NewRequest("GET", got, nil)
	req.Header.Set("Authorization", "Bearer not-forwarded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "png bytes" {
		t.Fatal(rec.Code, rec.Body.String())
	}
}
