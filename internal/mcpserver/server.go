// Package mcpserver 将现有媒体 API 作为 MCP 工具发布。
package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const imageSaveInstructions = " Each image has a url. Download absolute URLs directly. Resolve relative URLs against the gateway origin and send the gateway key to that origin only. Save the original to .medias/images/ under the current project unless the user specifies a different path. Report the saved relative path."

type gatewayOriginKey struct{}

// New 创建无状态 Streamable HTTP 服务和图片下载路由。
func New(api http.Handler, maxBodyBytes int64, dbPath, publicOrigin string) http.Handler {
	relay := newChannelRelay(publicOrigin)
	audio := &audioFiles{dir: audioDir(dbPath)}
	cache := &mediaCache{items: make(map[string]cachedMedia)}
	s := mcp.NewServer(&mcp.Implementation{Name: "ai-media-gateway", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: "Call list_models with the relevant kind (image, video, or speech) and use a model ID and parameters supported by its capabilities. For speech, list_voices shows available voices and the voice mode. For video, keep the task ID and poll get_video every 3–5 seconds until a terminal status. Save successful media outputs under the current project unless the user specifies a different path. Use .medias/images/ for images, .medias/audio/ for speech, and .medias/videos/ for video. Verify the file was saved and report its project-relative path using forward slashes.",
	})
	addTool(s, "list_models", "List enabled media models and their supported parameters. Filter by kind when you know which media you need.", true,
		func(ctx context.Context, in modelListInput) (*mcp.CallToolResult, error) {
			path := "/v1/models"
			if in.Kind != "" {
				path += "?" + url.Values{"kind": {in.Kind}}.Encode()
			}
			return callJSON(ctx, api, http.MethodGet, path, nil)
		})
	addTool(s, "list_voices", "List available voices and the voice mode for a speech model.", true,
		func(ctx context.Context, in voiceInput) (*mcp.CallToolResult, error) {
			return callJSON(ctx, api, http.MethodGet, "/v1/audio/voices?"+url.Values{"model": {in.Model}}.Encode(), nil)
		})
	addTool(s, "generate_image", "Generate images from a prompt."+imageSaveInstructions, false,
		func(ctx context.Context, in imageInput) (*mcp.CallToolResult, error) {
			return callImage(ctx, api, "/v1/images/generations", struct {
				imageInput
				ResponseFormat string `json:"response_format"`
			}{in, "url"}, cache)
		})
	addTool(s, "edit_image", "Edit images supplied as HTTP(S) URLs or data URLs."+imageSaveInstructions, false,
		func(ctx context.Context, in editInput) (*mcp.CallToolResult, error) {
			if len(in.Images) == 0 {
				return nil, errors.New("images must contain at least one image")
			}
			return callImage(ctx, api, "/v1/images/edits", struct {
				editInput
				ResponseFormat string `json:"response_format"`
			}{in, "url"}, cache)
		})
	addTool(s, "create_video", "Submit a video generation job and return its task ID. Poll get_video for the result and save the completed video to .medias/videos/ under the current project unless the user specifies a different path.", false,
		func(ctx context.Context, in videoInput) (*mcp.CallToolResult, error) {
			return callVideo(ctx, api, http.MethodPost, "/v1/videos", in)
		})
	addTool(s, "get_video", "Get a video task's status. On completion, download the download_path relative to the gateway origin with the gateway key. Save to .medias/videos/ under the current project unless the user specifies a different path. Report the saved relative path.", true,
		func(ctx context.Context, in taskInput) (*mcp.CallToolResult, error) {
			if in.ID == "" || in.ID == "." || in.ID == ".." || strings.ContainsAny(in.ID, `/\`) {
				return nil, errors.New("invalid video task ID")
			}
			return callVideo(ctx, api, http.MethodGet, "/v1/videos/"+url.PathEscape(in.ID), nil)
		})
	addTool(s, "generate_speech", "Synthesize speech. Use the model's supported voice mode and format. Download the returned absolute url directly without gateway credentials (gateway-hosted links expire after 15 minutes; upstream URLs follow provider expiry) and save the file by its actual MIME type to .medias/audio/ under the current project unless the user specifies a different path. Report the saved relative path.", false,
		func(ctx context.Context, in speechInput) (*mcp.CallToolResult, error) {
			return callSpeech(ctx, api, in, audio)
		})

	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          maxBodyBytes,
		PropagateRequestCancellation: true,
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		origin := url.URL{Scheme: scheme, Host: r.Host}
		ctx := r.Context()
		if relay.public != nil && strings.EqualFold(r.Host, relay.public.Host) {
			ctx = context.WithValue(ctx, relayKey{}, relay)
			origin = *relay.public
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(ctx, gatewayOriginKey{}, origin)))
	})))
	mux.HandleFunc(ImageDownloadRoute, cache.serve)
	mux.HandleFunc(AudioDownloadRoute, audio.serve)
	mux.HandleFunc(ChannelMediaRoute, relay.serve)
	return mux
}

func addTool[In any](s *mcp.Server, name, description string, readOnly bool, call func(context.Context, In) (*mcp.CallToolResult, error)) {
	mcp.AddTool(s, &mcp.Tool{
		Name: name, Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		result, err := call(ctx, in)
		return result, nil, err
	})
}

type modelListInput struct {
	Kind string `json:"kind,omitempty" jsonschema:"Filter by media kind: image, video, or speech. Omit to list all kinds."`
}

type voiceInput struct {
	Model string `json:"model" jsonschema:"Speech model ID from list_models"`
}

type imageInput struct {
	Model       string         `json:"model" jsonschema:"Image model ID from list_models"`
	Prompt      string         `json:"prompt" jsonschema:"Image generation or edit instructions"`
	N           int            `json:"n,omitempty" jsonschema:"Number of images (default 1)"`
	Size        string         `json:"size,omitempty" jsonschema:"Size supported by the model"`
	AspectRatio string         `json:"aspect_ratio,omitempty" jsonschema:"Aspect ratio such as 16:9"`
	Quality     string         `json:"quality,omitempty" jsonschema:"Quality supported by the model"`
	Background  string         `json:"background,omitempty" jsonschema:"Background option supported by the model"`
	Resolution  string         `json:"resolution,omitempty" jsonschema:"Resolution supported by the model"`
	Extra       map[string]any `json:"extra,omitempty" jsonschema:"Model-specific options"`
}

type editInput struct {
	imageInput
	Images []string `json:"images" jsonschema:"One or more input images as HTTP(S) URLs or data URLs"`
	Mask   string   `json:"mask,omitempty" jsonschema:"An optional mask as an HTTP(S) URL or data URL"`
}

type videoInput struct {
	Model         string         `json:"model" jsonschema:"Video model ID from list_models"`
	Prompt        string         `json:"prompt" jsonschema:"Video generation instructions"`
	Seconds       int            `json:"seconds,omitempty" jsonschema:"Duration in whole seconds"`
	Size          string         `json:"size,omitempty" jsonschema:"Size supported by the model"`
	Resolution    string         `json:"resolution,omitempty" jsonschema:"Resolution supported by the model"`
	Ratio         string         `json:"ratio,omitempty" jsonschema:"Aspect ratio such as 16:9"`
	Mode          string         `json:"mode,omitempty" jsonschema:"Use frames for fixed frames or reference for general references"`
	GenerateAudio *bool          `json:"generate_audio,omitempty" jsonschema:"Generate a soundtrack if supported"`
	Watermark     *bool          `json:"watermark,omitempty" jsonschema:"Enable or disable a watermark if supported"`
	FirstFrame    string         `json:"first_frame,omitempty" jsonschema:"First frame as an HTTP(S) URL or data URL"`
	LastFrame     string         `json:"last_frame,omitempty" jsonschema:"Last frame as an HTTP(S) URL or data URL"`
	Images        []string       `json:"images,omitempty" jsonschema:"Reference images as HTTP(S) URLs or data URLs"`
	Videos        []string       `json:"videos,omitempty" jsonschema:"Reference videos as HTTP(S) URLs or data URLs"`
	Audios        []string       `json:"audios,omitempty" jsonschema:"Reference audio as HTTP(S) URLs or data URLs"`
	Extra         map[string]any `json:"extra,omitempty" jsonschema:"Model-specific options"`
}

type taskInput struct {
	ID string `json:"id" jsonschema:"Video task ID from create_video"`
}

type speechInput struct {
	Model          string         `json:"model" jsonschema:"Speech model ID from list_models"`
	Input          string         `json:"input" jsonschema:"Text to speak"`
	Voice          string         `json:"voice,omitempty" jsonschema:"Voice ID, preset, description or reference audio data URL according to the model's voice mode"`
	ResponseFormat string         `json:"response_format,omitempty" jsonschema:"Audio format supported by the model, such as mp3 or wav"`
	Speed          float64        `json:"speed,omitempty" jsonschema:"Speaking speed if supported"`
	Instructions   string         `json:"instructions,omitempty" jsonschema:"Speaking style instructions if supported"`
	Extra          map[string]any `json:"extra,omitempty" jsonschema:"Model-specific options"`
}
