package chatgpt2api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"ai-media-gateway/internal/media"
	"ai-media-gateway/internal/provider"
)

func vendor(t *testing.T, fn http.HandlerFunc) provider.Call {
	t.Helper()
	s := httptest.NewServer(fn)
	t.Cleanup(s.Close)
	return provider.Call{Provider: provider.ProviderConfig{BaseURL: s.URL + "/v1/"}, Account: provider.AccountConfig{APIKey: "fake-secret"}, Model: provider.ModelConfig{Upstream: "gpt-image-2.6"}, HTTP: s.Client()}
}

func TestGenerateImage(t *testing.T) {
	c := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		var got imageInput
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		if r.Method != "POST" || r.URL.Path != "/v1/images/generations" || r.Header.Get("Authorization") != "Bearer fake-secret" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		if got.Model != "gpt-image-2.6" || got.Prompt != "circle" || got.N != 2 || got.Size != "1536x1024" || got.Quality != "high" {
			t.Errorf("params: %+v", got)
		}
		switch got.ResponseFormat {
		case "b64_json":
			io.WriteString(w, `{"data":[{"b64_json":"YWJj"},{"b64_json":"ZGVm"}]}`)
		case "url":
			io.WriteString(w, `{"data":[{"url":"https://images.example/one.png"},{"url":"https://images.example/two.png"}]}`)
		default:
			t.Errorf("response format: %q", got.ResponseFormat)
		}
	})
	for _, tc := range []struct{ format, b64, url string }{{"", "YWJj", ""}, {"url", "", "https://images.example/one.png"}} {
		out, err := (Adapter{}).GenerateImage(t.Context(), c, media.ImageRequest{N: 2, Prompt: "circle", Size: "1536x1024", Quality: "high", ResponseFormat: tc.format})
		if err != nil || len(out.Images) != 2 || out.Images[0].B64 != tc.b64 || out.Images[0].URL != tc.url {
			t.Fatalf("out = %+v, err = %v", out, err)
		}
	}
}

func TestEditMixedReferencesKeepsOrder(t *testing.T) {
	c := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		var got imageInput
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/v1/images/edits" || r.Header.Get("Content-Type") != "application/json" || len(got.Images) != 2 || got.Images[0].ImageURL != "https://input.example/ref.png" || got.Images[1].ImageURL != "data:image/png;base64,cmVm" || got.Mask == nil || got.Mask.ImageURL != "https://input.example/mask.png" {
			t.Errorf("edit request: %s %+v", r.URL.Path, got)
		}
		io.WriteString(w, `{"data":[{"b64_json":"YWJj"}]}`)
	})
	_, err := (Adapter{}).GenerateImage(t.Context(), c, media.ImageRequest{N: 1, Prompt: "edit", Edit: true, Images: []media.Input{{URL: "https://input.example/ref.png"}, {Data: []byte("ref"), MIME: "image/png"}}, Mask: &media.Input{URL: "https://input.example/mask.png"}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpstreamSize(t *testing.T) {
	for _, tc := range []struct{ size, aspectRatio, want string }{
		{"", "", ""}, {"1536x1024", "", "1536x1024"}, {"auto", "", "auto"},
		{"", "auto", "auto"}, {"1:1", "", "1024x1024"}, {"3:4", "", "1024x1365"},
		{"4:3", "", "1365x1024"}, {"9:16", "", "1088x1920"}, {"16:9", "", "1920x1088"},
		{"1024x1024", "16:9", "1920x1088"},
	} {
		got, err := upstreamSize(tc.size, tc.aspectRatio)
		if err != nil || got != tc.want {
			t.Errorf("upstreamSize(%q, %q) = %q, %v; want %q", tc.size, tc.aspectRatio, got, err, tc.want)
		}
	}
}

func TestImageValidationDoesNotSubmit(t *testing.T) {
	var calls atomic.Int32
	c := vendor(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
	})
	for _, r := range []media.ImageRequest{
		{Prompt: "test", N: 5}, {Prompt: "test", N: 1, Edit: true},
		{Prompt: "test", N: 1, ResponseFormat: "png"}, {Prompt: "test", N: 1, Edit: true, Images: []media.Input{{}}},
		{Prompt: "test", N: 1, AspectRatio: "2:3"}, {Prompt: "test", N: 1, Size: "3:2"},
	} {
		if _, err := (Adapter{}).GenerateImage(t.Context(), c, r); !errors.Is(err, media.ErrBadRequest) {
			t.Fatalf("request %+v: %v", r, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid request reached upstream")
	}
}

func TestImageUpstreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		class      media.ErrorClass
		final      bool
		retry      time.Duration
	}{
		{"auth", `{"detail":{"error":"fake-secret"}}`, 401, media.ClassAuth, false, 0},
		{"rate", `{}`, 429, media.ClassRateLimit, false, 7 * time.Second},
		{"quota", `{"error":{"code":"insufficient_quota"}}`, 429, media.ClassQuota, false, 0},
		{"content", `{"error":{"type":"content_policy_violation"}}`, 400, media.ClassContent, false, 0},
		{"server", `{}`, 502, media.ClassUpstream, true, 0},
		{"malformed", `{`, 200, media.ClassUpstream, true, 0},
		{"empty", `{"data":[{}]}`, 200, media.ClassUpstream, true, 0},
		{"invalid base64", `{"data":[{"b64_json":"not an image!"}]}`, 200, media.ClassUpstream, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := vendor(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			_, err := (Adapter{}).GenerateImage(t.Context(), c, media.ImageRequest{N: 1, Prompt: "test"})
			var u *media.UpstreamError
			if !errors.As(err, &u) || u.Class != tc.class || u.Final != tc.final || u.RetryAfter != tc.retry || u.Message == "fake-secret" {
				t.Fatalf("unexpected error: %#v (%v)", u, err)
			}
		})
	}
}

func TestImageReadTimeoutIsFinal(t *testing.T) {
	c := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	c.Timeout = 500 * time.Millisecond
	_, err := (Adapter{}).GenerateImage(context.Background(), c, media.ImageRequest{N: 1, Prompt: "test"})
	var u *media.UpstreamError
	if !errors.As(err, &u) || u.Class != media.ClassUpstream || !u.Final {
		t.Fatalf("expected final upstream error, got %v", err)
	}
}
