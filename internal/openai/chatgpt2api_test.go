package openai_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"ai-media-gateway/internal/media"
	_ "ai-media-gateway/internal/provider/chatgpt2api"
	"ai-media-gateway/internal/store"
)

func TestChatGPT2APIImageRoutes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-key" {
			t.Error("missing upstream account credential")
		}
		switch r.URL.Path {
		case "/v1/images/generations":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != "gpt-image-2.6" || body["response_format"] != "b64_json" || body["size"] != "1920x1088" || body["aspect_ratio"] != nil {
				t.Errorf("generation body %v, err %v", body, err)
			}
			io.WriteString(w, `{"data":[{"b64_json":"Z2Vu"}]}`)
		case "/v1/images/edits":
			if r.Header.Get("Content-Type") == "application/json" {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["size"] != "1024x1365" || body["aspect_ratio"] != nil {
					t.Errorf("JSON edit body %v, err %v", body, err)
				}
				io.WriteString(w, `{"data":[{"b64_json":"ZWRpdA=="}]}`)
				return
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer r.MultipartForm.RemoveAll()
			if r.FormValue("model") != "gpt-image-2.6" || r.FormValue("prompt") != "paint blue" || r.FormValue("size") != "1088x1920" || r.FormValue("aspect_ratio") != "" {
				t.Errorf("unexpected edit fields: %+v", r.MultipartForm.Value)
			}
			for name, want := range map[string][]string{"image": {"first", "second"}, "mask": {"mask"}} {
				files := r.MultipartForm.File[name]
				if len(files) != len(want) {
					t.Errorf("%s: got %d files, want %d", name, len(files), len(want))
					continue
				}
				for i, file := range files {
					f, err := file.Open()
					if err != nil {
						t.Error(err)
						continue
					}
					b, err := io.ReadAll(f)
					f.Close()
					if err != nil || string(b) != want[i] {
						t.Errorf("%s[%d] = %q, %v", name, i, b, err)
					}
				}
			}
			io.WriteString(w, `{"data":[{"b64_json":"ZWRpdA=="}]}`)
		default:
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(upstream.Close)
	e := newEnv(t)
	if err := e.st.CreateProvider(t.Context(), &store.Provider{ID: "c2", Type: "chatgpt2api", BaseURL: upstream.URL, ProxyURL: "direct", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	e.account(t, "c2-account", "c2", "upstream-key")
	if err := e.st.CreateModel(t.Context(), &store.Model{ID: "c2-image", ProviderID: "c2", Kind: media.KindImage, Upstream: "gpt-image-2.6", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	check := func(rec *httptest.ResponseRecorder, want string) {
		t.Helper()
		var body struct {
			Data []struct {
				B64 string `json:"b64_json"`
			} `json:"data"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || len(body.Data) != 1 || body.Data[0].B64 != want {
			t.Fatalf("response: %d %s", rec.Code, rec.Body)
		}
	}
	check(e.jsonReq("POST", "/v1/images/generations", map[string]any{"model": "c2-image", "prompt": "red circle", "size": "16:9"}), "Z2Vu")
	check(e.do(multipartReq(t, "/v1/images/edits", map[string]string{"model": "c2-image", "prompt": "paint blue", "aspect_ratio": "9:16"}, map[string][][]byte{"image[]": {[]byte("first"), []byte("second")}, "mask": {[]byte("mask")}})), "ZWRpdA==")
	check(e.jsonReq("POST", "/v1/images/edits", map[string]any{"model": "c2-image", "prompt": "paint blue", "aspect_ratio": "3:4", "images": []string{"https://input.example/ref.png"}}), "ZWRpdA==")
	models := e.jsonReq("GET", "/v1/models", nil)
	var listing struct {
		Data []struct {
			ID   string `json:"id"`
			Caps struct {
				Edit     bool     `json:"supports_edit"`
				Mask     bool     `json:"supports_mask"`
				MaxN     int      `json:"max_n"`
				SizeMode string   `json:"size_mode"`
				Sizes    []string `json:"sizes"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if models.Code != 200 || json.Unmarshal(models.Body.Bytes(), &listing) != nil || len(listing.Data) != 1 || listing.Data[0].ID != "c2-image" || !listing.Data[0].Caps.Edit || !listing.Data[0].Caps.Mask || listing.Data[0].Caps.MaxN != 4 {
	}
	caps := listing.Data[0].Caps
	if caps.SizeMode != "aspect_ratio" || !slices.Equal(caps.Sizes, []string{"auto", "1:1", "3:4", "4:3", "9:16", "16:9"}) {
		t.Fatalf("ratio capabilities: %+v", caps)
	}
}
