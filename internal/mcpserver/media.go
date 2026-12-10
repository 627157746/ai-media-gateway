package mcpserver

import (
	"ai-media-gateway/internal/provider"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxToolResponseBytes = 16 << 20

var errResponseTooLarge = errors.New("media gateway response exceeds the 16 MiB MCP limit")

// response 限制 MCP 调用缓冲的媒体大小，独立的 REST 下载仍按流式处理。
type response struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	tooLarge bool
	sink     io.Writer
	written  int
	writeErr error
}

func (r *response) Header() http.Header { return r.header }

func (r *response) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *response) Write(p []byte) (int, error) {
	if r.tooLarge || len(p) > maxToolResponseBytes-r.written {
		r.tooLarge = true
		return 0, errResponseTooLarge
	}
	r.WriteHeader(http.StatusOK)
	r.written += len(p)
	if r.sink != nil && r.status/100 == 2 {
		n, err := r.sink.Write(p)
		if err != nil {
			r.writeErr = err
		}
		return n, err
	}
	return r.body.Write(p)
}

func call(ctx context.Context, api http.Handler, method, path string, args any) (*response, error) {
	return callTo(ctx, api, method, path, args, nil)
}

func callTo(ctx context.Context, api http.Handler, method, path string, args any, sink io.Writer) (*response, error) {
	var body io.Reader
	if args != nil {
		data, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res := &response{header: make(http.Header), sink: sink}
	api.ServeHTTP(res, req)
	if res.writeErr != nil {
		return nil, res.writeErr
	}
	if res.tooLarge {
		return nil, errResponseTooLarge
	}
	if res.status/100 != 2 {
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(res.body.Bytes(), &failure) == nil && failure.Error.Message != "" {
			return nil, fmt.Errorf("media gateway (HTTP %d): %s", res.status, failure.Error.Message)
		}
		return nil, fmt.Errorf("media gateway returned HTTP %d", res.status)
	}
	return res, nil
}

func readObject(ctx context.Context, api http.Handler, method, path string, args any) (map[string]any, error) {
	res, err := call(ctx, api, method, path, args)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(res.body.Bytes(), &out); err != nil || out == nil {
		return nil, errors.New("media gateway returned an invalid JSON object")
	}
	return out, nil
}

func jsonResult(data map[string]any) (*mcp.CallToolResult, error) {
	text, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{
		StructuredContent: data,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(text)}},
	}, nil
}

func callJSON(ctx context.Context, api http.Handler, method, path string, args any) (*mcp.CallToolResult, error) {
	out, err := readObject(ctx, api, method, path, args)
	if err != nil {
		return nil, err
	}
	return jsonResult(out)
}

func callVideo(ctx context.Context, api http.Handler, method, path string, args any) (*mcp.CallToolResult, error) {
	out, err := readObject(ctx, api, method, path, args)
	if err != nil {
		return nil, err
	}
	// 相对网关地址由客户端解析，避免把上游地址当作网关下载地址。
	hasResult, _ := out["video_url"].(string)
	delete(out, "video_url")
	if id, _ := out["id"].(string); out["status"] == "completed" && hasResult != "" && id != "" {
		out["download_path"] = "/v1/videos/" + url.PathEscape(id) + "/content"
	}
	return jsonResult(out)
}

type imageItem struct {
	URL                string `json:"url"`
	RequiresGatewayKey bool   `json:"requires_gateway_key,omitempty"`
}

func callImage(ctx context.Context, api http.Handler, path string, args any, cache *mediaCache) (*mcp.CallToolResult, error) {
	ctx = provider.WithChannelSource(ctx)
	res, err := call(ctx, api, http.MethodPost, path, args)
	if err != nil {
		return nil, err
	}
	var out struct {
		Created int64 `json:"created"`
		Data    []struct {
			URL string `json:"url"`
			B64 []byte `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.body.Bytes(), &out); err != nil || len(out.Data) == 0 {
		return nil, errors.New("media gateway returned an invalid image result")
	}
	items := make([]imageItem, len(out.Data))
	var pending []cachedMedia
	var cachedIndices []int
	for i, img := range out.Data {
		switch {
		case img.URL != "":
			u, err := url.Parse(img.URL)
			if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
				return nil, errors.New("media gateway returned an invalid image URL")
			}
			link, err := channelLink(ctx, u, img.URL, "image/")
			if err != nil {
				return nil, err
			}
			items[i] = imageItem{URL: link}
		case len(img.B64) > 0:
			mimeType := http.DetectContentType(img.B64)
			if !strings.HasPrefix(mimeType, "image/") {
				return nil, errors.New("media gateway returned unrecognized image data")
			}
			pending = append(pending, cachedMedia{data: img.B64, mimeType: mimeType})
			cachedIndices = append(cachedIndices, i)
		default:
			return nil, errors.New("media gateway returned an empty image")
		}
	}
	paths, err := cache.put(imageDownloadPrefix, pending, time.Now())
	if err != nil {
		return nil, err
	}
	for i, path := range paths {
		items[cachedIndices[i]] = imageItem{URL: path, RequiresGatewayKey: true}
	}
	return jsonResult(map[string]any{"created": out.Created, "data": items})
}

func callSpeech(ctx context.Context, api http.Handler, in speechInput, cache *audioFiles) (*mcp.CallToolResult, error) {
	origin, ok := ctx.Value(gatewayOriginKey{}).(url.URL)
	if !ok || origin.Hostname() == "" {
		return nil, errors.New("missing gateway origin for speech download")
	}
	ctx = provider.WithChannelSource(ctx)
	path, err := cache.save(ctx, api, in)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(path, audioDownloadPrefix) {
		origin.Path = path
		path = origin.String()
	} else {
		u, err := url.Parse(path)
		if err != nil {
			return nil, err
		}
		path, err = channelLink(ctx, u, path, "audio/")
		if err != nil {
			return nil, err
		}
	}
	return jsonResult(map[string]any{"url": path})
}
