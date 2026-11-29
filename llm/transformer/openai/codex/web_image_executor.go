// 职责: 包装 codex 图像请求的 executor——codex /images 端点被拒（免费账号无
// entitlement）时，回退到 /backend-api/f/conversation 消费端对话式生图链路。
// 关联文件:
//
//	llm/transformer/openai/codex/web_image.go
//	llm/transformer/openai/codex/image_outbound.go
//
// 注意事项:
//
//	仅对官方 chatgpt.com 上游启用；兼容 relay 不实现这些私有端点。
//	回退只对明确的权限/路由错误（403/404/401）生效，避免把上游 5xx 也吞进慢速链路。
package codex

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// webImageFallbackExecutor tries the native codex images endpoint first and
// falls back to the consumer /f/conversation picture_v2 flow when the account
// has no images entitlement on the codex surface.
type webImageFallbackExecutor struct {
	inner pipeline.Executor
}

func (e *webImageFallbackExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	if request == nil || request.RequestType != llm.RequestTypeImage.String() {
		return e.inner.Do(ctx, request)
	}
	resp, err := e.inner.Do(ctx, request)
	if err == nil {
		return resp, nil
	}
	var httpErr *httpclient.Error
	if !errors.As(err, &httpErr) || !isImagesEntitlementError(httpErr.StatusCode) {
		return nil, err
	}
	fallback, fbErr := e.generateViaConversation(ctx, request)
	if fbErr != nil {
		// Surface the web-flow error: it carries the actionable detail
		// (e.g. sentinel challenge failure), while the codex error only
		// says "Forbidden".
		return nil, fmt.Errorf("codex images rejected (HTTP %d) and web conversation fallback failed: %w", httpErr.StatusCode, fbErr)
	}
	return fallback, nil
}

func isImagesEntitlementError(status int) bool {
	return status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusUnauthorized
}

func (e *webImageFallbackExecutor) DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return e.inner.DoStream(ctx, request)
}

// generateViaConversation drives the multi-step consumer web flow and returns
// a synthesized OpenAI Images JSON response.
func (e *webImageFallbackExecutor) generateViaConversation(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	accessToken := ""
	if request.Auth != nil {
		accessToken = request.Auth.APIKey
	}
	if accessToken == "" {
		if auth := request.Headers.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			accessToken = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	if accessToken == "" {
		return nil, fmt.Errorf("web image fallback requires an access token")
	}
	input, err := e.parseImageRequest(ctx, request.Body)
	if err != nil {
		return nil, err
	}
	client := newWebImageClient(e.inner, accessToken)
	body, err := client.generateImages(ctx, input)
	if err != nil {
		return nil, err
	}
	return &httpclient.Response{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		Body:       body,
		Request:    request,
	}, nil
}

// parseImageRequest extracts prompt/model/options and decodes reference images
// from the transformed Images request body.
func (e *webImageFallbackExecutor) parseImageRequest(ctx context.Context, body []byte) (*webImageInput, error) {
	root := gjson.ParseBytes(body)
	input := &webImageInput{
		Prompt:         root.Get("prompt").String(),
		Model:          root.Get("model").String(),
		Size:           root.Get("size").String(),
		Quality:        root.Get("quality").String(),
		OutputFormat:   root.Get("output_format").String(),
		ResponseFormat: root.Get("response_format").String(),
	}
	if input.Prompt == "" {
		return nil, fmt.Errorf("web image fallback: missing prompt")
	}
	for i, item := range root.Get("images").Array() {
		data, mime, err := e.resolveImageReference(ctx, item)
		if err != nil {
			return nil, fmt.Errorf("reference image %d: %w", i+1, err)
		}
		ref, err := decodeWebImageRef(i, data, mime)
		if err != nil {
			return nil, err
		}
		input.References = append(input.References, *ref)
	}
	return input, nil
}

// resolveImageReference turns an images[] element into raw bytes.
// Supported: data: URLs and http(s) URLs. file_id references are OpenAI-side
// ids meaningless to the consumer endpoint and are rejected.
func (e *webImageFallbackExecutor) resolveImageReference(ctx context.Context, item gjson.Result) ([]byte, string, error) {
	imageURL := item.Get("image_url").String()
	if item.Get("file_id").String() != "" {
		return nil, "", fmt.Errorf("file_id references are not supported by the web conversation flow")
	}
	if strings.HasPrefix(imageURL, "data:") {
		mime := "image/png"
		payload := imageURL
		if idx := strings.Index(imageURL, ","); idx >= 0 {
			header := imageURL[:idx]
			payload = imageURL[idx+1:]
			if semi := strings.Index(header, ";"); semi >= 0 {
				mime = header[5:semi]
			}
		}
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, "", fmt.Errorf("invalid data URL: %w", err)
		}
		return data, mime, nil
	}
	if strings.HasPrefix(imageURL, "http://") || strings.HasPrefix(imageURL, "https://") {
		resp, err := e.inner.Do(ctx, &httpclient.Request{
			Method:      http.MethodGet,
			URL:         imageURL,
			Headers:     http.Header{"User-Agent": {"axonhub-web-image/1.0"}},
			RequestType: llm.RequestTypeImage.String(),
		})
		if err != nil {
			return nil, "", fmt.Errorf("fetch reference image: %w", err)
		}
		mime := http.DetectContentType(resp.Body)
		if ct := resp.Headers.Get("Content-Type"); ct != "" {
			mime = strings.Split(ct, ";")[0]
		}
		return resp.Body, mime, nil
	}
	if imageURL != "" {
		// Bare base64 without data: prefix.
		if data, err := base64.StdEncoding.DecodeString(imageURL); err == nil && len(data) > 0 {
			return data, "", nil
		}
	}
	return nil, "", fmt.Errorf("unsupported image reference")
}
