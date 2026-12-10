package server

import (
	"net/http"

	"ai-media-gateway/internal/accounts"
	"ai-media-gateway/internal/config"
	"ai-media-gateway/internal/httpx"
	"ai-media-gateway/internal/mcpserver"
	"ai-media-gateway/internal/store"
)

// Deps are the wiring inputs for the HTTP tree.
type Deps struct {
	Config config.Config
	Store  *store.Store
	Pool   *accounts.Pool
	Admin  http.Handler
	OpenAI http.Handler // mounted under /v1/ behind gateway auth
	Web    http.Handler // admin UI, mounted at / without auth
}

// New builds the root handler: recovery → request id → CORS → request log →
// body limit → routes (per-subtree auth).
func New(d Deps) http.Handler {
	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", healthz)
	if d.OpenAI != nil {
		root.Handle("/v1/", gatewayAuth(d.Store, d.Config.AdminToken, d.OpenAI))
		// MCP 已在外层完成鉴权，内部直接复用媒体路由和生成日志。
		api := recoverer(requestLog(d.Store, d.OpenAI))
		mcp := mcpserver.New(api, d.Config.MaxBodyBytes, d.Config.DBPath, d.Config.MCPPublicOrigin)
		mediaMCP := gatewayAuth(d.Store, "", mcp)
		root.Handle("/mcp", mediaMCP)
		root.Handle(mcpserver.ImageDownloadRoute, mediaMCP)
		root.Handle(mcpserver.AudioDownloadRoute, mcp)
		root.Handle(mcpserver.ChannelMediaRoute, mcp)
	}
	if d.Admin != nil {
		root.Handle("/admin/", adminAuth(d.Config.AdminToken, d.Admin))
	}
	if d.Web != nil {
		root.Handle("/", d.Web)
	}

	var h http.Handler = root
	h = bodyLimit(h, d.Config.MaxBodyBytes)
	h = requestLog(d.Store, h)
	h = cors(h, d.Config.CORSOrigins)
	h = requestID(h)
	h = recoverer(h)
	return h
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}
