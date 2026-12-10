package server_test

// 本文件覆盖 /mcp 的握手、工具发现、业务调用与关键失败路径。
// 所有请求都走真实的 httptest HTTP 栈（含网关鉴权、请求日志与 MCP 传输层），
// 但 /v1 由 mcpFakeAPI 代替，不接触任何真实网关、密钥或厂商上游。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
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

// mcpImageBytes 生成可直接解码的真实图片字节，用于填充 fake /v1 的 b64_json。
func mcpImageBytes(t *testing.T, mimeType string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 0x33, G: 0x66, B: 0x99, A: 0xff})
	var buf bytes.Buffer
	var err error
	switch mimeType {
	case "image/png":
		err = png.Encode(&buf, img)
	case "image/jpeg":
		err = jpeg.Encode(&buf, img, nil)
	default:
		t.Fatalf("测试不支持的图片类型 %q", mimeType)
	}
	if err != nil {
		t.Fatalf("编码测试图片 %s 失败: %v", mimeType, err)
	}
	return buf.Bytes()
}

// mcpB64 把图片字节编码成 REST 响应里的 b64_json。
func mcpB64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// mcpImageREST 构造真实 REST 图片响应体：data[] 里混用 b64_json 与 url，
// 由 MCP 层统一改写成 url（Base64 走短时缓存下载地址）。
func mcpImageREST(items ...map[string]any) map[string]any {
	data := make([]any, 0, len(items))
	for _, it := range items {
		data = append(data, it)
	}
	return map[string]any{"created": 1, "data": data}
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
	// png / jpg 是测试用的真实图片字节，保证 MCP 层能按内容识别类型。
	png []byte
	jpg []byte
}

func (f *mcpFakeAPI) handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		data := []any{
			map[string]any{"id": "img-b64", "object": "model", "kind": "image", "owned_by": "p1"},
			map[string]any{"id": "tts-ok", "object": "model", "kind": "speech", "owned_by": "p1"},
		}
		// 支持 list_models 的 kind 过滤，未知 kind 视为空结果。
		if kind := r.URL.Query().Get("kind"); kind != "" {
			filtered := []any{}
			for _, item := range data {
				m, _ := item.(map[string]any)
				if m["kind"] == kind {
					filtered = append(filtered, item)
				}
			}
			data = filtered
		}
		mcpWriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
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
		case "tts-url":
			w.Header().Set("Location", "https://cdn.example.com/voice.mp3?sig=abc")
			w.WriteHeader(http.StatusNoContent)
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

// images 是 fake /v1 的图片端点，按真实 REST 形状返回 data[].b64_json / data[].url。
// img-b64 模拟 Muse 类模型：即使被要求 response_format=url 也只回内联 Base64，
// 由 MCP 层转成短时缓存的 /mcp/images/ 下载地址。
func (f *mcpFakeAPI) images(w http.ResponseWriter, r *http.Request) {
	body := f.record(r)
	switch model := mcpStr(body["model"]); model {
	case "img-b64":
		mcpWriteJSON(w, http.StatusOK, mcpImageREST(map[string]any{"b64_json": mcpB64(f.png)}))
	case "img-url":
		mcpWriteJSON(w, http.StatusOK, mcpImageREST(map[string]any{"url": mcpTestImageURL}))
	case "img-multi":
		mcpWriteJSON(w, http.StatusOK, mcpImageREST(
			map[string]any{"b64_json": mcpB64(f.jpg)},
			map[string]any{"url": mcpTestImageURL},
		))
	case "img-multi-url-first":
		mcpWriteJSON(w, http.StatusOK, mcpImageREST(
			map[string]any{"url": mcpTestImageURL},
			map[string]any{"b64_json": mcpB64(f.jpg)},
		))
	case "img-bad-url":
		// 上游给出不能对外使用的地址（非 http/https）：MCP 层直接报错。
		mcpWriteJSON(w, http.StatusOK, mcpImageREST(map[string]any{"url": "ftp://cdn.example.com/out.png"}))
	case "img-not-image":
		// REST 层照常返回，MCP 转换时识别内容类型失败，转成工具错误。
		mcpWriteJSON(w, http.StatusOK, mcpImageREST(map[string]any{"b64_json": mcpB64([]byte("not an image"))}))
	case "img-empty":
		// 上游没有返回任何图片：data 为空数组，由 MCP 转换层报错。
		mcpWriteJSON(w, http.StatusOK, mcpImageREST())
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

// mcpTestImageURL 是 fake /v1 返回的 url 型图片结果。
const mcpTestImageURL = "https://cdn.example.com/out.png"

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
	api := &mcpFakeAPI{png: mcpImageBytes(t, "image/png"), jpg: mcpImageBytes(t, "image/jpeg")}
	f := &mcpFixture{t: t, st: st, api: api, key: key}
	f.srv = server.New(server.Deps{
		Config: config.Config{DBPath: filepath.Join(t.TempDir(), "gateway.db"), AdminToken: "adm-token", MaxBodyBytes: 4 << 20, CORSOrigins: []string{"*"}},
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

	for name, directory := range map[string]string{
		"generate_image":  ".medias/images/",
		"edit_image":      ".medias/images/",
		"generate_speech": ".medias/audio/",
		"create_video":    ".medias/videos/",
		"get_video":       ".medias/videos/",
	} {
		if !strings.Contains(tools[name].Description, directory) || !strings.Contains(init.Instructions, directory) {
			t.Fatalf("%s 缺少本地保存目录 %q", name, directory)
		}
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
			props, _ := schema["properties"].(map[string]any)
			kind, _ := props["kind"].(map[string]any)
			if kind["type"] != "string" {
				t.Fatalf("list_models kind schema = %v", kind)
			}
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

// mcpCachedURLPrefix 是 MCP 层为内联 Base64 图片生成的缓存下载地址前缀。
const mcpCachedURLPrefix = "/mcp/images/"

// mcpImageWant 描述一条期望的图片结果：url 为 mcpCachedURLPrefix 时表示
// 任意一个缓存下载地址（并要求 requires_gateway_key=true），否则按原样比对。
type mcpImageWant struct {
	URL    string
	Cached bool
}

// mcpRequireImageData 断言图片工具统一返回 URL：structuredContent 是
// {created, data:[{url}]}，content 是同一份 JSON 的文本，不再内嵌 Base64。
// 返回 structuredContent 里的真实 url 列表，便于后续下载校验。
func mcpRequireImageData(t *testing.T, res *mcp.CallToolResult, want ...mcpImageWant) []string {
	t.Helper()
	got := mcpStructured(t, res)
	if got["created"] == nil {
		t.Fatalf("structuredContent 缺少 created: %v", got)
	}
	data, _ := got["data"].([]any)
	if len(data) != len(want) {
		t.Fatalf("data 条目数 = %d，期望 %d: %s", len(data), len(want), mcpMustJSON(t, got))
	}
	urls := make([]string, 0, len(want))
	for i, w := range want {
		item, ok := data[i].(map[string]any)
		if !ok {
			t.Fatalf("第 %d 条 data 不是对象: %v", i, data[i])
		}
		u, _ := item["url"].(string)
		if _, ok := item["b64_json"]; ok {
			t.Fatalf("第 %d 条不应携带 b64_json: %v", i, item)
		}
		if w.Cached {
			if !strings.HasPrefix(u, mcpCachedURLPrefix) {
				t.Fatalf("第 %d 条 url = %q，期望 %s 开头", i, u, mcpCachedURLPrefix)
			}
			if item["requires_gateway_key"] != true || len(item) != 2 {
				t.Fatalf("第 %d 条应为网关密钥下载项: %v", i, item)
			}
		} else {
			if u != w.URL {
				t.Fatalf("第 %d 条 url = %q，期望原样 %q", i, u, w.URL)
			}
			if _, ok := item["requires_gateway_key"]; ok || len(item) != 1 {
				t.Fatalf("第 %d 条应为原样 URL 项: %v", i, item)
			}
		}
		urls = append(urls, u)
	}

	// content 只有一条文本，内容是同一份 JSON，不发 Base64。
	if len(res.Content) != 1 {
		t.Fatalf("content 条目数 = %d，期望 1", len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content 类型 = %T，期望 text", res.Content[0])
	}
	if strings.Contains(tc.Text, "b64_json") {
		t.Fatalf("content 不应包含 Base64: %s", tc.Text)
	}
	var fromText map[string]any
	if err := json.Unmarshal([]byte(tc.Text), &fromText); err != nil {
		t.Fatalf("content 不是 JSON: %v (%s)", err, tc.Text)
	}
	if mcpMustJSON(t, fromText) != mcpMustJSON(t, got) {
		t.Fatalf("content 与 structuredContent 不一致: %s vs %s", tc.Text, mcpMustJSON(t, got))
	}
	return urls
}

// download 用给定密钥通过真实 HTTP 栈下载 MCP 返回的相对路径。
func (f *mcpFixture) download(t *testing.T, path, token string) (int, http.Header, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.Bytes()
}

// requireCachedImage 断言缓存地址能凭同一网关密钥下载到原始图片字节。
func (f *mcpFixture) requireCachedImage(t *testing.T, path string, want []byte, wantMIME string) {
	t.Helper()
	if code, _, _ := f.download(t, path, ""); code != http.StatusUnauthorized {
		t.Fatalf("无密钥下载 %s 状态码 = %d，期望 401", path, code)
	}
	code, header, body := f.download(t, path, f.key)
	if code != http.StatusOK {
		t.Fatalf("下载 %s 状态码 = %d，期望 200", path, code)
	}
	if ct := header.Get("Content-Type"); ct != wantMIME {
		t.Fatalf("下载 %s Content-Type = %q，期望 %q", path, ct, wantMIME)
	}
	if !bytes.Equal(body, want) {
		t.Fatalf("下载 %s 的字节与上游图片不一致: %d vs %d", path, len(body), len(want))
	}
}

func mcpMustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("JSON 编码失败: %v", err)
	}
	return string(raw)
}

// mcpRequireImageRequest 断言图片工具转发给 REST 的请求体：必须显式要求 url 结果。
func mcpRequireImageRequest(t *testing.T, call mcpFakeCall, path, model string) {
	t.Helper()
	if call.Method != http.MethodPost || call.Path != path {
		t.Fatalf("上游调用 = %+v", call)
	}
	if mcpStr(call.Body["model"]) != model {
		t.Fatalf("上游 model = %v，期望 %q", call.Body["model"], model)
	}
	if mcpStr(call.Body["response_format"]) != "url" {
		t.Fatalf("上游 response_format = %v，期望 url", call.Body["response_format"])
	}
}

// TestMCPGenerateImage 覆盖生图：上游只回 Base64 时转成网关缓存下载地址，
// 原生 URL 原样透传，混合结果保持 data[] 顺序。
func TestMCPGenerateImage(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	// Muse 类模型忽略 response_format，只回 b64_json：改由 /mcp/images/ 提供下载。
	res := f.callTool("generate_image", map[string]any{
		"model": "img-b64", "prompt": "一只橘猫", "size": "1024x1024",
	})
	mcpRequireOK(t, res)
	urls := mcpRequireImageData(t, res, mcpImageWant{Cached: true})
	call := f.api.last(t)
	mcpRequireImageRequest(t, call, "/v1/images/generations", "img-b64")
	if mcpStr(call.Body["prompt"]) != "一只橘猫" || mcpStr(call.Body["size"]) != "1024x1024" {
		t.Fatalf("上游请求体 = %v", call.Body)
	}
	// 缓存地址通过真实 HTTP 鉴权下载到与上游完全一致的 PNG。
	f.requireCachedImage(t, urls[0], f.api.png, "image/png")

	// 原生 https URL：原样透传，不加 requires_gateway_key。
	res = f.callTool("generate_image", map[string]any{"model": "img-url", "prompt": "p"})
	mcpRequireOK(t, res)
	mcpRequireImageData(t, res, mcpImageWant{URL: mcpTestImageURL})
	mcpRequireImageRequest(t, f.api.last(t), "/v1/images/generations", "img-url")

	// 混合结果（Base64 在前）：顺序与 REST data[] 一致。
	res = f.callTool("generate_image", map[string]any{"model": "img-multi", "prompt": "p"})
	mcpRequireOK(t, res)
	urls = mcpRequireImageData(t, res, mcpImageWant{Cached: true}, mcpImageWant{URL: mcpTestImageURL})
	f.requireCachedImage(t, urls[0], f.api.jpg, "image/jpeg")

	// 混合结果（URL 在前）：证明缓存与透传都按原位回填。
	res = f.callTool("generate_image", map[string]any{"model": "img-multi-url-first", "prompt": "p"})
	mcpRequireOK(t, res)
	urls = mcpRequireImageData(t, res, mcpImageWant{URL: mcpTestImageURL}, mcpImageWant{Cached: true})
	f.requireCachedImage(t, urls[1], f.api.jpg, "image/jpeg")

	// 两次缓存的地址互不相同，避免同一 id 复用。
	first := mcpRequireImageData(t, f.callTool("generate_image", map[string]any{"model": "img-b64", "prompt": "p"}), mcpImageWant{Cached: true})
	if first[0] == urls[1] {
		t.Fatalf("缓存地址重复使用: %s", first[0])
	}
}

// TestMCPEditImage 覆盖改图：images 原样转发，结果同样统一为 URL。
func TestMCPEditImage(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	images := []any{"data:image/png;base64,QUJD", "https://cdn.example.com/in.png"}
	res := f.callTool("edit_image", map[string]any{
		"model": "img-multi", "prompt": "换成夜景", "images": images,
	})
	mcpRequireOK(t, res)
	urls := mcpRequireImageData(t, res, mcpImageWant{Cached: true}, mcpImageWant{URL: mcpTestImageURL})
	call := f.api.last(t)
	mcpRequireImageRequest(t, call, "/v1/images/edits", "img-multi")
	got, _ := call.Body["images"].([]any)
	if len(got) != 2 || got[0] != images[0] || got[1] != images[1] {
		t.Fatalf("images 转发 = %v", call.Body["images"])
	}
	f.requireCachedImage(t, urls[0], f.api.jpg, "image/jpeg")

	// 改图也接受纯 Base64 结果：同样转成可下载地址。
	res = f.callTool("edit_image", map[string]any{
		"model": "img-b64", "prompt": "p", "images": []any{"data:image/png;base64,QUJD"},
	})
	mcpRequireOK(t, res)
	urls = mcpRequireImageData(t, res, mcpImageWant{Cached: true})
	mcpRequireImageRequest(t, f.api.last(t), "/v1/images/edits", "img-b64")
	f.requireCachedImage(t, urls[0], f.api.png, "image/png")
}

// TestMCPListModelsByKind 覆盖 list_models 的 kind 筛选与非法 kind 报错。
func TestMCPListModelsByKind(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	if err := e.st.CreateProvider(ctx, &store.Provider{ID: "p1", Type: "t", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, model := range []*store.Model{
		{ID: "img", ProviderID: "p1", Kind: "image", Upstream: "u", Enabled: true},
		{ID: "voice", ProviderID: "p1", Kind: "speech", Upstream: "u", Enabled: true},
		{ID: "video-off", ProviderID: "p1", Kind: "video", Upstream: "u", Enabled: false},
	} {
		if err := e.st.CreateModel(ctx, model); err != nil {
			t.Fatal(err)
		}
	}
	hs := httptest.NewServer(e.srv)
	t.Cleanup(hs.Close)
	f := &mcpFixture{t: t, key: e.key, hs: hs}
	f.connect()

	for _, tc := range []struct {
		kind string
		ids  []string
	}{
		{kind: "", ids: []string{"img", "voice"}},
		{kind: "image", ids: []string{"img"}},
		{kind: "speech", ids: []string{"voice"}},
		{kind: "video", ids: []string{}},
	} {
		args := map[string]any{}
		if tc.kind != "" {
			args["kind"] = tc.kind
		}
		res := f.callTool("list_models", args)
		mcpRequireOK(t, res)
		out := mcpStructured(t, res)
		data, ok := out["data"].([]any)
		if !ok || len(data) != len(tc.ids) {
			t.Fatalf("kind=%q: 模型列表 = %v，期望 ID %v", tc.kind, out, tc.ids)
		}
		for i, item := range data {
			model, ok := item.(map[string]any)
			if !ok || model["id"] != tc.ids[i] || model["capabilities"] == nil {
				t.Fatalf("kind=%q: 模型条目 = %v", tc.kind, item)
			}
		}
	}

	res := f.callTool("list_models", map[string]any{"kind": "audio"})
	if !res.IsError || !strings.Contains(mcpText(t, res), "kind must be image, video, or speech") {
		t.Fatalf("非法 kind 的返回值 = %+v", res)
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

func TestMCPNativeSpeechURL(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()
	result := mcpStructured(t, f.callTool("generate_speech", map[string]any{"model": "tts-url", "input": "hi"}))
	if len(result) != 1 || result["url"] != "https://cdn.example.com/voice.mp3?sig=abc" {
		t.Fatalf("unexpected result: %v", result)
	}
}

// TestMCPGenerateSpeech 覆盖语音下载地址、鉴权与原始文件。
func TestMCPGenerateSpeech(t *testing.T) {
	f := newMCPFixture(t)
	f.connect()

	res := f.callTool("generate_speech", map[string]any{
		"model": "tts-ok", "input": "你好，世界", "voice": "v-1", "response_format": "mp3",
	})
	mcpRequireOK(t, res)
	result := mcpStructured(t, res)
	path, _ := result["url"].(string)
	if _, exists := result["download_path"]; exists {
		t.Fatal("unexpected relative download path")
	}
	if !strings.HasPrefix(path, f.hs.URL+"/mcp/audio/") || len(result) != 1 {
		t.Fatalf("unexpected speech result: %v", result)
	}
	if len(res.Content) != 1 {
		t.Fatalf("unexpected content: %v", res.Content)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, path) {
		t.Fatal("missing download path in text content")
	}
	code, header, body := f.download(t, path, "")
	if code != http.StatusOK || header.Get("Content-Type") != "audio/mpeg" || string(body) != "ID3fakemp3" {
		t.Fatalf("anonymous download: status=%d headers=%v body=%q", code, header, body)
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

	// 空结果与非法图片由 MCP 转换层判定，REST 层本身仍是 200。
	t.Run("图片结果为空", func(t *testing.T) {
		res := f.callTool("generate_image", map[string]any{"model": "img-empty", "prompt": "p"})
		mcpRequireError(t, res, "invalid image result")
	})

	t.Run("图片数据不是图片", func(t *testing.T) {
		res := f.callTool("generate_image", map[string]any{"model": "img-not-image", "prompt": "p"})
		mcpRequireError(t, res, "unrecognized image data")
	})

	// 不能对外使用的上游地址（非 http/https）直接报错，不落地成缓存地址。
	t.Run("图片 URL 非法", func(t *testing.T) {
		res := f.callTool("generate_image", map[string]any{"model": "img-bad-url", "prompt": "p"})
		mcpRequireError(t, res, "invalid image URL")
	})

	// 缓存地址本身也受网关鉴权保护：伪造 id 一律 404。
	t.Run("缓存图片 id 不存在", func(t *testing.T) {
		if code, _, _ := f.download(t, mcpCachedURLPrefix+"not-a-real-id", f.key); code != http.StatusNotFound {
			t.Fatalf("未知图片 id 状态码 = %d，期望 404", code)
		}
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

	// 图片工具把 REST b64_json 转成缓存下载地址，同样只算一次生成日志。
	mcpRequireOK(t, f.callTool("edit_image", map[string]any{"model": "img-b64", "prompt": "p", "images": []any{"data:image/png;base64,QUJD"}}))
	logs, err = f.st.ListRequestLogs(context.Background(), "", time.Time{}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 || logs[0].Endpoint != "POST /v1/images/edits" {
		t.Fatalf("改图调用未写入生成日志: %+v", logs)
	}

	mcpRequireOK(t, f.callTool("generate_speech", map[string]any{"model": "tts-ok", "input": "hi"}))
	logs, err = f.st.ListRequestLogs(context.Background(), "", time.Time{}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 || logs[0].Endpoint != "POST /v1/audio/speech" {
		t.Fatalf("语音调用未写入生成日志: %+v", logs)
	}
}
