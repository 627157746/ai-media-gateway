package server_test

// 本文件覆盖 /mcp 的握手、工具发现、业务调用与关键失败路径。
// 所有请求都走真实的 httptest HTTP 栈（含网关鉴权、请求日志与 MCP 传输层），
// 但 /v1 由 mcpFakeAPI 代替，不接触任何真实网关、密钥或厂商上游。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ai-media-gateway/internal/config"
	"ai-media-gateway/internal/server"
	"ai-media-gateway/internal/store"
)

// mcpPNG 是带 PNG 签名的极小字节串：足以让 http.DetectContentType 判成 image/png。
func mcpPNG() []byte {
	return append([]byte("\x89PNG\r\n\x1a\n"), 0x00, 0x01, 0x02, 0x03)
}

// mcpFakeCall 记录 fake /v1 收到的一次调用，用于断言 MCP 工具的转发细节。
type mcpFakeCall struct {
	Method string
	Path   string
	Query  url.Values
	Body   map[string]any
}

// mcpFakeAPI 是 /v1 的替身：只按模型名返回预设结果。
type mcpFakeAPI struct {
	mu    sync.Mutex
	calls []mcpFakeCall
}

func (f *mcpFakeAPI) handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		mcpWriteJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{"id": "img-b64", "object": "model", "kind": "image", "owned_by": "p1"},
				map[string]any{"id": "tts-ok", "object": "model", "kind": "speech", "owned_by": "p1"},
			},
		})
	})
	m.HandleFunc("GET /v1/audio/voices", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		mcpWriteJSON(w, http.StatusOK, map[string]any{
			"object":     "list",
			"voice_mode": "preset",
			"data": []any{
				map[string]any{"id": "v-1", "name": "Alice", "object": "voice"},
			},
		})
	})
	m.HandleFunc("POST /v1/images/generations", f.images)
	m.HandleFunc("POST /v1/images/edits", f.images)
	m.HandleFunc("POST /v1/videos", func(w http.ResponseWriter, r *http.Request) {
		body := f.record(r)
		model, _ := body["model"].(string)
		mcpWriteJSON(w, http.StatusOK, map[string]any{
			"id": "video_new", "object": "video", "model": model,
			"status": "queued", "progress": 0, "created_at": 1,
			"completed_at": nil, "error": nil,
		})
	})
	m.HandleFunc("GET /v1/videos/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		switch id := r.PathValue("id"); id {
		case "video_done":
			mcpWriteJSON(w, http.StatusOK, map[string]any{
				"id": id, "object": "video", "model": "vid",
				"status": "completed", "progress": 100, "created_at": 1, "completed_at": 2,
				"error":     nil,
				"video_url": "https://cdn.example.com/out.mp4",
			})
		case "video_failed":
			mcpWriteJSON(w, http.StatusOK, map[string]any{
				"id": id, "object": "video", "model": "vid",
				"status": "failed", "progress": 0, "created_at": 1, "completed_at": 2,
				"error": map[string]any{"message": "上游渲染失败", "code": "video_error"},
			})
		case "video_missing":
			mcpWriteJSON(w, http.StatusNotFound, map[string]any{
				"error": map[string]any{"message": "video task not found", "type": "not_found", "code": "not_found"},
			})
		default:
			mcpWriteJSON(w, http.StatusOK, map[string]any{
				"id": id, "object": "video", "model": "vid",
				"status": "in_progress", "progress": 40, "created_at": 1,
				"completed_at": nil, "error": nil,
			})
		}
	})
	m.HandleFunc("POST /v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		body := f.record(r)
		switch body["model"] {
		case "tts-ok":
			w.Header().Set("Content-Type", "audio/mpeg")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ID3fakemp3"))
		case "tts-text":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not audio"))
		default:
			mcpWriteJSON(w, http.StatusNotFound, map[string]any{
				"error": map[string]any{"message": "model not found: " + mcpStr(body["model"]), "type": "invalid_request_error", "code": "model_not_found"},
			})
		}
	})
	return m
}

func (f *mcpFakeAPI) images(w http.ResponseWriter, r *http.Request) {
	body := f.record(r)
	switch model := mcpStr(body["model"]); model {
	case "img-b64":
		mcpWriteJSON(w, http.StatusOK, map[string]any{
			"created": 1,
			"data":    []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(mcpPNG())}},
		})
	case "img-url":
		mcpWriteJSON(w, http.StatusOK, map[string]any{
			"created": 1,
			"data":    []any{map[string]any{"url": "https://cdn.example.com/out.png"}},
		})
	case "img-not-image":
		mcpWriteJSON(w, http.StatusOK, map[string]any{
			"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString([]byte("plain text"))}},
		})
	case "img-empty":
		mcpWriteJSON(w, http.StatusOK, map[string]any{"data": []any{}})
	case "img-missing":
		mcpWriteJSON(w, http.StatusNotFound, map[string]any{
			"error": map[string]any{"message": "model not found: " + model, "type": "invalid_request_error", "code": "model_not_found"},
		})
	case "img-upstream":
		mcpWriteJSON(w, http.StatusBadGateway, map[string]any{
			"error": map[string]any{"message": "upstream_auth: bad key", "type": "upstream_auth", "code": "upstream_auth"},
		})
	default:
		mcpWriteJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{"message": "unsupported fake model " + model, "type": "invalid_request_error"},
		})
	}
}

// record 读取并保存一次调用，返回解析后的 JSON body（非 JSON 时为 nil）。
func (f *mcpFakeAPI) record(r *http.Request) map[string]any {
	var body map[string]any
	if r.Body != nil {
		if data, err := io.ReadAll(r.Body); err == nil && len(data) > 0 {
			_ = json.Unmarshal(data, &body)
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, mcpFakeCall{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: body})
	f.mu.Unlock()
	return body
}

func (f *mcpFakeAPI) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *mcpFakeAPI) call(t *testing.T, i int) mcpFakeCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 || i >= len(f.calls) {
		t.Fatalf("第 %d 次上游调用不存在，共 %d 次", i, len(f.calls))
	}
	return f.calls[i]
}

func (f *mcpFakeAPI) last(t *testing.T) mcpFakeCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("没有收到任何 /v1 调用")
	}
	return f.calls[len(f.calls)-1]
}

func mcpWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func mcpStr(v any) string {
	s, _ := v.(string)
	return s
}

// mcpBearerToken 给 MCP 客户端的每个请求加上网关 Bearer 密钥。
type mcpBearerToken struct{ token string }

func (b mcpBearerToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

type mcpFixture struct {
	t   *testing.T
	st  *store.Store
	api *mcpFakeAPI
	key string
	srv http.Handler
	hs  *httptest.Server
	cs  *mcp.ClientSession
	ctx context.Context
}

func newMCPFixture(t *testing.T) *mcpFixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	_, key, err := st.CreateAPIKey(context.Background(), "mcp-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	api := &mcpFakeAPI{}
	f := &mcpFixture{t: t, st: st, api: api, key: key}
	f.srv = server.New(server.Deps{
		Config: config.Config{AdminToken: "adm-token", MaxBodyBytes: 4 << 20, CORSOrigins: []string{"*"}},
		Store:  st,
		OpenAI: api.handler(),
	})
	f.hs = httptest.NewServer(f.srv)
	t.Cleanup(f.hs.Close)
	return f
}

// connect 用官方 Go SDK 客户端完成真实握手（无状态 Streamable HTTP）。
func (f *mcpFixture) connect() *mcp.ClientSession {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	f.t.Cleanup(cancel)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "1.0.0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             f.hs.URL + "/mcp",
			HTTPClient:           &http.Client{Transport: mcpBearerToken{f.key}},
			DisableStandaloneSSE: true,
		}, nil)
	if err != nil {
		f.t.Fatalf("MCP 握手失败: %v", err)
	}
	f.t.Cleanup(func() { _ = cs.Close() })
	f.cs, f.ctx = cs, ctx
	return cs
}

// raw 发出未经 MCP 客户端包装的原始 HTTP 请求，用于鉴权与方法断言。
func (f *mcpFixture) raw(method, path, body, token string) *httptest.ResponseRecorder {
	f.t.Helper()
	var rdr io.Reader = strings.NewReader(body)
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec
}

func (f *mcpFixture) callTool(name string, args map[string]any) *mcp.CallToolResult {
	f.t.Helper()
	res, err := f.cs.CallTool(f.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		f.t.Fatalf("调用工具 %s 失败: %v", name, err)
	}
	if res == nil {
		f.t.Fatalf("调用工具 %s 返回 nil", name)
	}
	return res
}

// structured 把 structuredContent 还原成 map，避免 json.Number 干扰断言。
func mcpStructured(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.StructuredContent == nil {
		t.Fatalf("structuredContent 缺失，content=%+v", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("structuredContent 无法重新编码: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("structuredContent 不是 JSON 对象: %v (%s)", err, raw)
	}
	return out
}

func mcpText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
			b.WriteString("\n")
		}
	}
	return strings.TrimSpace(b.String())
}

func mcpRequireOK(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	if res.IsError {
		t.Fatalf("工具返回错误: %s", mcpText(t, res))
	}
}

func mcpRequireError(t *testing.T, res *mcp.CallToolResult, want ...string) string {
	t.Helper()
	if !res.IsError {
		t.Fatalf("期望 IsError，实际成功: content=%+v structured=%+v", res.Content, res.StructuredContent)
	}
	text := mcpText(t, res)
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("错误信息缺少 %q: %s", w, text)
		}
	}
	return text
}

// TestMCPHandshakeAndToolDiscovery 覆盖 initialize 握手与 tools/list 发现。
func TestMCPHandshakeAndToolDiscovery(t *testing.T) {
	f := newMCPFixture(t)
	cs := f.connect()

	init := cs.InitializeResult()
	if init == nil || init.ServerInfo == nil {
		t.Fatalf("缺少 initialize 结果: %+v", init)
	}
	if init.ServerInfo.Name != "ai-media-gateway" || init.ServerInfo.Version != "1.0.0" {
		t.Fatalf("serverInfo: %+v", init.ServerInfo)
	}
	if init.Capabilities == nil || init.Capabilities.Tools == nil {
		t.Fatalf("未声明 tools 能力: %+v", init.Capabilities)
	}
	if strings.TrimSpace(init.Instructions) == "" {
		t.Fatal("instructions 为空")
	}

	var names []string
	tools := map[string]*mcp.Tool{}
	for tool, err := range cs.Tools(f.ctx, nil) {
		if err != nil {
			t.Fatalf("tools/list 失败: %v", err)
		}
		names = append(names, tool.Name)
		tools[tool.Name] = tool
	}
	// SDK 按名字排序返回，断言集合而不是顺序。
	want := []string{"list_models", "list_voices", "generate_image", "edit_image", "create_video", "get_video", "generate_speech"}
	sortedNames := slices.Clone(names)
	sortedWant := slices.Clone(want)
	slices.Sort(sortedNames)
	slices.Sort(sortedWant)
	if !slices.Equal(sortedNames, sortedWant) {
		t.Fatalf("工具列表 = %v，期望 %v", names, want)
	}

	// 只读工具必须声明 readOnlyHint，生成类工具不能声明。
	for name, readOnly := range map[string]bool{
		"list_models": true, "list_voices": true, "get_video": true,
		"generate_image": false, "edit_image": false,
		"create_video": false, "generate_speech": false,
	} {
		tool := tools[name]
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != readOnly {
			t.Fatalf("%s readOnlyHint 期望 %v: %+v", name, readOnly, tool.Annotations)
		}
	}

	// 入参 schema：最外层必须是 object，生成工具必须要求 model/prompt。
	for _, name := range want {
		raw, err := json.Marshal(tools[name].InputSchema)
		if err != nil {
			t.Fatalf("%s schema 无法编码: %v", name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s schema 不是 JSON 对象: %v", name, err)
		}
		if schema["type"] != "object" {
			t.Fatalf("%s schema type = %v", name, schema["type"])
		}
		required := mcpRequired(schema)
		var must []string
		switch name {
		case "list_models":
		case "list_voices":
			must = []string{"model"}
		case "get_video":
			must = []string{"id"}
		case "edit_image":
			must = []string{"model", "prompt", "images"}
		case "generate_speech":
			must = []string{"model", "input"}
		default: // generate_image / create_video
			must = []string{"model", "prompt"}
		}
		if len(required) != len(must) {
			t.Fatalf("%s 必填参数 = %v，期望 %v", name, required, must)
		}
		for _, k := range must {
			if !slices.Contains(required, k) {
				t.Fatalf("%s 必填参数缺 %s: %v", name, k, required)
			}
		}
	}
	if f.api.callCount() != 0 {
		t.Fatalf("发现阶段不应访问 /v1: %d 次", f.api.callCount())
	}
}

func mcpRequired(schema map[string]any) []string {
	list, _ := schema["required"].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// TestMCPListToolsPassthrough 覆盖 list_models / list_voices：/v1 JSON 原样进入 structuredContent。
func TestMCPListToolsPassthrough(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	res := f.callTool("list_models", map[string]any{})
	mcpRequireOK(t, res)
	models := mcpStructured(t, res)
	if models["object"] != "list" {
		t.Fatalf("list_models structuredContent = %v", models)
	}
	data, _ := models["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("模型条目数 = %d", len(data))
	}
	first, _ := data[0].(map[string]any)
	if first["id"] != "img-b64" || first["kind"] != "image" || first["owned_by"] != "p1" {
		t.Fatalf("模型条目 = %v", first)
	}
	// 文本内容与 structuredContent 表达同一份数据。
	var fromText map[string]any
	if err := json.Unmarshal([]byte(mcpText(t, res)), &fromText); err != nil {
		t.Fatalf("text content 不是 JSON: %v", err)
	}
	if fromText["object"] != "list" {
		t.Fatalf("text content = %v", fromText)
	}
	if c := f.api.last(t); c.Method != http.MethodGet || c.Path != "/v1/models" {
		t.Fatalf("上游调用 = %+v", c)
	}

	res = f.callTool("list_voices", map[string]any{"model": "tts-ok"})
	mcpRequireOK(t, res)
	voices := mcpStructured(t, res)
	if voices["voice_mode"] != "preset" {
		t.Fatalf("list_voices structuredContent = %v", voices)
	}
	items, _ := voices["data"].([]any)
	if len(items) != 1 {
		t.Fatalf("音色条目数 = %d", len(items))
	}
	if c := f.api.last(t); c.Path != "/v1/audio/voices" || c.Query.Get("model") != "tts-ok" {
		t.Fatalf("list_voices 上游调用 = %+v", c)
	}
}

// TestMCPGenerateImage 覆盖图片直返（MCP image）与 URL 降级（文本）。
func TestMCPGenerateImage(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	res := f.callTool("generate_image", map[string]any{
		"model": "img-b64", "prompt": "一只橘猫", "size": "1024x1024",
	})
	mcpRequireOK(t, res)
	if len(res.Content) != 1 {
		t.Fatalf("content 条目数 = %d", len(res.Content))
	}
	img, ok := res.Content[0].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("content 类型 = %T，期望 image", res.Content[0])
	}
	if img.MIMEType != "image/png" {
		t.Fatalf("mimeType = %q", img.MIMEType)
	}
	if string(img.Data) != string(mcpPNG()) {
		t.Fatalf("图片字节 = %v", img.Data)
	}
	call := f.api.last(t)
	if call.Method != http.MethodPost || call.Path != "/v1/images/generations" {
		t.Fatalf("上游调用 = %+v", call)
	}
	if mcpStr(call.Body["model"]) != "img-b64" || mcpStr(call.Body["prompt"]) != "一只橘猫" || mcpStr(call.Body["size"]) != "1024x1024" {
		t.Fatalf("上游请求体 = %v", call.Body)
	}

	// URL 形态：没有 b64 时把链接作为文本内容返回。
	res = f.callTool("generate_image", map[string]any{"model": "img-url", "prompt": "p"})
	mcpRequireOK(t, res)
	if text := mcpText(t, res); text != "https://cdn.example.com/out.png" {
		t.Fatalf("URL 文本内容 = %q", text)
	}
	if len(res.Content) != 1 {
		t.Fatalf("URL 形态 content 条目数 = %d", len(res.Content))
	}
	if _, ok := res.Content[0].(*mcp.TextContent); !ok {
		t.Fatalf("URL 形态 content 类型 = %T", res.Content[0])
	}
}

// TestMCPEditImage 覆盖 edit_image 的 images 字符串数组转发。
func TestMCPEditImage(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	images := []any{"data:image/png;base64,QUJD", "https://cdn.example.com/in.png"}
	res := f.callTool("edit_image", map[string]any{
		"model": "img-b64", "prompt": "换成夜景", "images": images,
	})
	mcpRequireOK(t, res)
	img, ok := res.Content[0].(*mcp.ImageContent)
	if !ok || img.MIMEType != "image/png" {
		t.Fatalf("编辑结果 = %+v", res.Content)
	}
	call := f.api.last(t)
	if call.Path != "/v1/images/edits" {
		t.Fatalf("上游调用 = %+v", call)
	}
	got, _ := call.Body["images"].([]any)
	if len(got) != 2 || got[0] != images[0] || got[1] != images[1] {
		t.Fatalf("images 转发 = %v", call.Body["images"])
	}
}

// TestMCPVideoLifecycle 覆盖 create_video → get_video 的状态与 download_path 改写。
func TestMCPVideoLifecycle(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	res := f.callTool("create_video", map[string]any{
		"model": "vid", "prompt": "海边日落", "seconds": 5, "ratio": "16:9",
	})
	mcpRequireOK(t, res)
	created := mcpStructured(t, res)
	if created["id"] != "video_new" || created["status"] != "queued" || created["object"] != "video" {
		t.Fatalf("create_video structuredContent = %v", created)
	}
	if _, ok := created["download_path"]; ok {
		t.Fatalf("未完成的任务不应带 download_path: %v", created)
	}
	if _, ok := created["video_url"]; ok {
		t.Fatalf("create_video 不应暴露 video_url: %v", created)
	}
	call := f.api.last(t)
	if call.Method != http.MethodPost || call.Path != "/v1/videos" {
		t.Fatalf("上游调用 = %+v", call)
	}
	if mcpStr(call.Body["prompt"]) != "海边日落" {
		t.Fatalf("上游请求体 = %v", call.Body)
	}

	// 进行中：保留原状
	res = f.callTool("get_video", map[string]any{"id": "video_run"})
	mcpRequireOK(t, res)
	running := mcpStructured(t, res)
	if running["status"] != "in_progress" || running["id"] != "video_run" {
		t.Fatalf("get_video 进行中 = %v", running)
	}
	if _, ok := running["download_path"]; ok {
		t.Fatalf("进行中不应带 download_path: %v", running)
	}

	// 完成：video_url 被移除，改出相对下载路径
	res = f.callTool("get_video", map[string]any{"id": "video_done"})
	mcpRequireOK(t, res)
	done := mcpStructured(t, res)
	if done["status"] != "completed" || done["id"] != "video_done" {
		t.Fatalf("get_video 完成 = %v", done)
	}
	if _, ok := done["video_url"]; ok {
		t.Fatalf("completed 不应残留 video_url: %v", done)
	}
	if done["download_path"] != "/v1/videos/video_done/content" {
		t.Fatalf("download_path = %v", done["download_path"])
	}
	if call := f.api.last(t); call.Path != "/v1/videos/video_done" {
		t.Fatalf("上游调用 = %+v", call)
	}

	// 失败：保留 error，无 download_path
	res = f.callTool("get_video", map[string]any{"id": "video_failed"})
	mcpRequireOK(t, res)
	failed := mcpStructured(t, res)
	if failed["status"] != "failed" {
		t.Fatalf("get_video 失败态 = %v", failed)
	}
	errObj, _ := failed["error"].(map[string]any)
	if mcpStr(errObj["message"]) != "上游渲染失败" {
		t.Fatalf("失败原因 = %v", failed["error"])
	}
	if _, ok := failed["download_path"]; ok {
		t.Fatalf("失败任务不应带 download_path: %v", failed)
	}
}

// TestMCPGenerateSpeech 覆盖语音合成返回 AudioContent。
func TestMCPGenerateSpeech(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	res := f.callTool("generate_speech", map[string]any{
		"model": "tts-ok", "input": "你好，世界", "voice": "v-1", "response_format": "mp3",
	})
	mcpRequireOK(t, res)
	if len(res.Content) != 1 {
		t.Fatalf("content 条目数 = %d", len(res.Content))
	}
	audio, ok := res.Content[0].(*mcp.AudioContent)
	if !ok {
		t.Fatalf("content 类型 = %T，期望 audio", res.Content[0])
	}
	if audio.MIMEType != "audio/mpeg" {
		t.Fatalf("mimeType = %q", audio.MIMEType)
	}
	if string(audio.Data) != "ID3fakemp3" {
		t.Fatalf("音频字节 = %q", audio.Data)
	}
	call := f.api.last(t)
	if call.Path != "/v1/audio/speech" {
		t.Fatalf("上游调用 = %+v", call)
	}
	if mcpStr(call.Body["model"]) != "tts-ok" || mcpStr(call.Body["input"]) != "你好，世界" || mcpStr(call.Body["voice"]) != "v-1" {
		t.Fatalf("上游请求体 = %v", call.Body)
	}
}

// TestMCPToolFailures 覆盖校验、网关错误、上游错误与响应体不可用的失败路径。
func TestMCPToolFailures(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	t.Run("必填参数缺失", func(t *testing.T) {
		before := f.api.callCount()
		res := f.callTool("generate_image", map[string]any{"model": "img-b64"})
		mcpRequireError(t, res, "prompt")
		if f.api.callCount() != before {
			t.Fatalf("参数校验失败仍访问了上游: %d → %d", before, f.api.callCount())
		}
	})

	t.Run("edit_image 缺少输入图", func(t *testing.T) {
		before := f.api.callCount()
		res := f.callTool("edit_image", map[string]any{"model": "img-b64", "prompt": "p", "images": []any{}})
		mcpRequireError(t, res, "images must contain at least one image")
		if f.api.callCount() != before {
			t.Fatalf("空 images 仍访问了上游: %d → %d", before, f.api.callCount())
		}
	})

	t.Run("文档不存在的模型", func(t *testing.T) {
		res := f.callTool("generate_image", map[string]any{"model": "img-missing", "prompt": "p"})
		mcpRequireError(t, res, "model not found: img-missing", "404")
	})

	t.Run("上游鉴权失败", func(t *testing.T) {
		res := f.callTool("generate_image", map[string]any{"model": "img-upstream", "prompt": "p"})
		mcpRequireError(t, res, "upstream_auth: bad key", "502")
	})

	t.Run("图片结果为空", func(t *testing.T) {
		res := f.callTool("generate_image", map[string]any{"model": "img-empty", "prompt": "p"})
		mcpRequireError(t, res, "invalid image result")
	})

	t.Run("图片数据不是图片", func(t *testing.T) {
		res := f.callTool("generate_image", map[string]any{"model": "img-not-image", "prompt": "p"})
		mcpRequireError(t, res, "unrecognized image data")
	})

	t.Run("音频类型不对", func(t *testing.T) {
		res := f.callTool("generate_speech", map[string]any{"model": "tts-text", "input": "hi"})
		mcpRequireError(t, res, "invalid audio data")
	})

	t.Run("语音模型不存在", func(t *testing.T) {
		res := f.callTool("generate_speech", map[string]any{"model": "tts-missing", "input": "hi"})
		mcpRequireError(t, res, "model not found: tts-missing", "404")
	})

	t.Run("视频任务不存在", func(t *testing.T) {
		res := f.callTool("get_video", map[string]any{"id": "video_missing"})
		mcpRequireError(t, res, "video task not found", "404")
	})

	t.Run("视频 id 非法", func(t *testing.T) {
		before := f.api.callCount()
		res := f.callTool("get_video", map[string]any{"id": "../etc/passwd"})
		mcpRequireError(t, res, "invalid video task ID")
		if f.api.callCount() != before {
			t.Fatalf("非法 id 仍访问了上游: %d → %d", before, f.api.callCount())
		}
	})

	// 业务错误必须以 IsError 结果返回而不是 JSON-RPC 错误：上面的断言已经证明
	// CallTool 没有报协议错误；这里再确认错误结果不带 structuredContent。
	res := f.callTool("get_video", map[string]any{"id": "video_missing"})
	if res.StructuredContent != nil {
		t.Fatalf("错误结果不应带 structuredContent: %+v", res.StructuredContent)
	}
}

// TestMCPAuth 覆盖 /mcp 的鉴权：sk-mg 网关密钥可用，admin token 不被接受。
func TestMCPAuth(t *testing.T) {
	f := newMCPFixture(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

	cases := []struct {
		name  string
		token string
		want  int
	}{
		{"无密钥", "", http.StatusUnauthorized},
		{"错误密钥", "sk-mg-wrong", http.StatusUnauthorized},
		{"admin token", "adm-token", http.StatusUnauthorized},
		{"近似 admin token", "adm-token-x", http.StatusUnauthorized},
		{"网关密钥", f.key, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.raw(http.MethodPost, "/mcp", body, tc.token)
			if rec.Code != tc.want {
				t.Fatalf("状态码 = %d，期望 %d，body=%s", rec.Code, tc.want, rec.Body)
			}
			if tc.want == http.StatusUnauthorized {
				var out struct {
					Error struct {
						Message string `json:"message"`
						Code    string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error.Code != "invalid_api_key" {
					t.Fatalf("鉴权错误形状 = %s", rec.Body)
				}
			}
		})
	}
	// 未鉴权请求不得穿透到媒体路由。
	if f.api.callCount() != 0 {
		t.Fatalf("鉴权失败仍访问了 /v1: %d 次", f.api.callCount())
	}
}

// TestMCPMethodNotAllowed 覆盖无状态模式下只接受 POST。
func TestMCPMethodNotAllowed(t *testing.T) {
	f := newMCPFixture(t)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec := f.raw(method, "/mcp", "", f.key)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /mcp 状态码 = %d", method, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodPost) {
			t.Fatalf("%s Allow = %q", method, allow)
		}
	}
}

// TestMCPNotMountedWithoutOpenAI 覆盖未配置 d.OpenAI 时不挂载 /mcp。
func TestMCPNotMountedWithoutOpenAI(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "nomcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := server.New(server.Deps{
		Config: config.Config{AdminToken: "adm-token", MaxBodyBytes: 1 << 20, CORSOrigins: []string{"*"}},
		Store:  st,
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer adm-token")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未挂载时 /mcp 状态码 = %d", rec.Code)
	}
}

// TestMCPRequestLogReuse 覆盖 MCP 生成调用复用既有 request_logs。
func TestMCPRequestLogReuse(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	mcpRequireOK(t, f.callTool("list_models", map[string]any{}))
	mcpRequireOK(t, f.callTool("get_video", map[string]any{"id": "video_done"}))
	logs, err := f.st.ListRequestLogs(context.Background(), "", time.Time{}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 0 {
		t.Fatalf("列表/轮询请求不应写入生成日志: %+v", logs[0])
	}

	mcpRequireOK(t, f.callTool("generate_image", map[string]any{"model": "img-b64", "prompt": "p"}))
	logs, err = f.st.ListRequestLogs(context.Background(), "", time.Time{}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("生成日志条数 = %d", len(logs))
	}
	if logs[0].Endpoint != "POST /v1/images/generations" {
		t.Fatalf("生成日志 endpoint = %q", logs[0].Endpoint)
	}
	if logs[0].Status != http.StatusOK {
		t.Fatalf("生成日志 status = %d", logs[0].Status)
	}

	mcpRequireOK(t, f.callTool("generate_speech", map[string]any{"model": "tts-ok", "input": "hi"}))
	logs, err = f.st.ListRequestLogs(context.Background(), "", time.Time{}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 || logs[0].Endpoint != "POST /v1/audio/speech" {
		t.Fatalf("语音调用未写入生成日志: %+v", logs)
	}
}
