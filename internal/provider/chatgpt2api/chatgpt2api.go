// Package chatgpt2api implements the image API of a self-hosted chatgpt2api.
package chatgpt2api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"ai-media-gateway/internal/media"
	"ai-media-gateway/internal/provider"
	"ai-media-gateway/internal/provider/chatgpt2api/ratio"
)

type Adapter struct{}

func (Adapter) Type() string { return "chatgpt2api" }

func init() { provider.Register("chatgpt2api", Adapter{}) }

type imageReference struct {
	ImageURL string `json:"image_url"`
}

type imageInput struct {
	Model          string           `json:"model"`
	Prompt         string           `json:"prompt"`
	N              int              `json:"n"`
	Size           string           `json:"size,omitempty"`
	Quality        string           `json:"quality,omitempty"`
	ResponseFormat string           `json:"response_format"`
	Images         []imageReference `json:"images,omitempty"`
	Mask           *imageReference  `json:"mask,omitempty"`
}

func (Adapter) GenerateImage(ctx context.Context, c provider.Call, r media.ImageRequest) (*media.ImageResult, error) {
	if strings.TrimSpace(r.Prompt) == "" {
		return nil, fmt.Errorf("%w: prompt is required", media.ErrBadRequest)
	}
	if r.N < 1 || r.N > 4 {
		return nil, fmt.Errorf("%w: chatgpt2api n must be between 1 and 4", media.ErrBadRequest)
	}
	format := r.ResponseFormat
	if format == "" {
		format = "b64_json"
	}
	if format != "b64_json" && format != "url" {
		return nil, fmt.Errorf("%w: chatgpt2api response_format must be b64_json or url", media.ErrBadRequest)
	}
	path := "/images/generations"
	if r.Edit {
		path = "/images/edits"
		if len(r.Images) == 0 {
			return nil, fmt.Errorf("%w: chatgpt2api edits require at least one image", media.ErrBadRequest)
		}
	} else if len(r.Images) > 0 || r.Mask != nil {
		return nil, fmt.Errorf("%w: send reference images to /v1/images/edits", media.ErrBadRequest)
	}

	base, err := url.Parse(c.BaseURL(""))
	if err != nil || !isHTTP(base) || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, &media.UpstreamError{Class: media.ClassInvalid, Message: "configure a valid http(s) Base URL for chatgpt2api"}
	}
	endpoint := strings.TrimSuffix(strings.TrimRight(base.String(), "/"), "/v1") + "/v1" + path
	if c.Account.APIKey == "" {
		return nil, &media.UpstreamError{Class: media.ClassAuth, Message: "chatgpt2api account API key is required"}
	}

	size, err := upstreamSize(r.Size, r.AspectRatio)
	if err != nil {
		return nil, err
	}
	in := imageInput{Model: c.Model.Upstream, Prompt: r.Prompt, N: r.N, Size: size, Quality: r.Quality, ResponseFormat: format}
	body, contentType, err := encodeImage(in, r)
	if err != nil {
		return nil, err
	}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, &media.UpstreamError{Class: media.ClassInvalid, Message: "invalid chatgpt2api endpoint"}
	}
	req.Header.Set("Authorization", "Bearer "+c.Account.APIKey)
	req.Header.Set("Content-Type", contentType)
	client := *c.HTTP
	// Do not forward credentials or images to a redirected destination.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return nil, context.Canceled
		}
		wrapped := provider.TransportError(err, true)
		wrapped.Message = "chatgpt2api image request failed"
		if ctx.Err() == context.DeadlineExceeded {
			wrapped.Message = "chatgpt2api image request timed out"
		}
		return nil, wrapped
	}
	if resp.StatusCode/100 != 2 {
		return nil, statusError(resp)
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			B64 string `json:"b64_json"`
			URL string `json:"url"`
		} `json:"data"`
	}
	badResult := &media.UpstreamError{Class: media.ClassUpstream, Final: true, Message: "chatgpt2api returned an unusable image response"}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Data) == 0 {
		if ctx.Err() == context.Canceled {
			return nil, context.Canceled
		}
		return nil, badResult
	}
	result := &media.ImageResult{Images: make([]media.Asset, 0, len(out.Data))}
	for _, img := range out.Data {
		if format == "url" {
			u, err := url.Parse(img.URL)
			if err != nil || !isHTTP(u) || u.User != nil {
				return nil, badResult
			}
			result.Images = append(result.Images, media.Asset{URL: img.URL})
			continue
		}
		decoded := base64.NewDecoder(base64.StdEncoding, strings.NewReader(img.B64))
		if n, err := io.Copy(io.Discard, decoded); err != nil || n == 0 {
			return nil, badResult
		}
		result.Images = append(result.Images, media.Asset{B64: img.B64})
	}
	return result, nil
}

func upstreamSize(size, aspectRatio string) (string, error) {
	requested := strings.TrimSpace(aspectRatio)
	if requested == "" {
		requested = strings.TrimSpace(size)
		if !strings.Contains(requested, ":") {
			return size, nil // Preserve legacy size values such as 1536x1024.
		}
	}
	if mapped, ok := ratio.Size(requested); ok {
		return mapped, nil
	}
	return "", fmt.Errorf("%w: chatgpt2api aspect ratio must be one of %s", media.ErrBadRequest, strings.Join(ratio.Options(), ", "))
}

func isHTTP(u *url.URL) bool {
	return u != nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
}

func encodeImage(in imageInput, r media.ImageRequest) ([]byte, string, error) {
	multipartEdit := r.Edit
	for _, image := range r.Images {
		if err := validateReference(image); err != nil {
			return nil, "", err
		}
		multipartEdit = multipartEdit && image.URL == ""
	}
	if r.Mask != nil {
		if err := validateReference(*r.Mask); err != nil {
			return nil, "", err
		}
		multipartEdit = multipartEdit && r.Mask.URL == ""
	}
	if multipartEdit {
		return encodeEdit(in, r)
	}
	// Upstream reads multipart files before text fields. JSON keeps mixed
	// URL and data URL inputs in their original order without fetching URLs.
	for _, image := range r.Images {
		in.Images = append(in.Images, imageReference{ImageURL: image.DataURL()})
	}
	if r.Mask != nil {
		in.Mask = &imageReference{ImageURL: r.Mask.DataURL()}
	}
	body, err := json.Marshal(in)
	return body, "application/json", err
}

func validateReference(input media.Input) error {
	if input.URL != "" {
		u, err := url.Parse(input.URL)
		if err == nil && isHTTP(u) && u.User == nil {
			return nil
		}
		return fmt.Errorf("%w: invalid image reference URL", media.ErrBadRequest)
	}
	if len(input.Data) == 0 {
		return fmt.Errorf("%w: empty image or mask", media.ErrBadRequest)
	}
	return nil
}

func encodeEdit(in imageInput, r media.ImageRequest) ([]byte, string, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for k, v := range map[string]string{
		"model": in.Model, "prompt": in.Prompt, "n": strconv.Itoa(in.N),
		"size": in.Size, "quality": in.Quality, "response_format": in.ResponseFormat,
	} {
		if v != "" {
			if err := w.WriteField(k, v); err != nil {
				return nil, "", err
			}
		}
	}
	add := func(field string, img media.Input) error {
		name := img.Name
		if name == "" {
			name = field
		}
		disposition := mime.FormatMediaType("form-data", map[string]string{"name": field, "filename": name})
		contentType, _, err := mime.ParseMediaType(img.MIME)
		if err != nil || contentType == "application/octet-stream" {
			contentType = http.DetectContentType(img.Data)
		}
		part, err := w.CreatePart(textproto.MIMEHeader{"Content-Disposition": {disposition}, "Content-Type": {contentType}})
		if err != nil {
			return err
		}
		_, err = part.Write(img.Data)
		return err
	}
	for _, image := range r.Images {
		if err := add("image", image); err != nil {
			return nil, "", err
		}
	}
	if r.Mask != nil {
		if err := add("mask", *r.Mask); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return body.Bytes(), w.FormDataContentType(), nil
}

func statusError(resp *http.Response) error {
	var out struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(provider.ReadErrorBody(resp), &out)
	code, kind := out.Error.Code, out.Error.Type
	e := &media.UpstreamError{Status: resp.StatusCode, Message: "chatgpt2api rejected the image request"}
	switch status := resp.StatusCode; {
	case status == 401 || status == 403:
		e.Class, e.Message = media.ClassAuth, "chatgpt2api authentication failed"
	case status == 402 || (status == 429 && code == "insufficient_quota"):
		e.Class, e.Message = media.ClassQuota, "chatgpt2api has insufficient image quota"
	case status == 429:
		e.Class, e.RetryAfter = media.ClassRateLimit, provider.ParseRetryAfter(resp.Header)
	case status == 400 && (code == "content_policy_violation" || kind == "content_policy_violation"):
		e.Class, e.Code = media.ClassContent, "content_policy_violation"
	case status == 400 && code == "upstream_prepare_rejected":
		e.Class, e.Code = media.ClassInvalid, "upstream_prepare_rejected"
	case status == 400 || status == 404 || status == 413 || status == 415 || status == 422:
		e.Class = media.ClassInvalid
	default:
		// A synchronous 5xx does not tell us whether an image job was started.
		e.Class, e.Final = media.ClassUpstream, true
	}
	return e
}
