// 职责: 实现 ChatGPT 消费端 /backend-api/f/conversation 的免费账号出图链路
// （sentinel chat-requirements → PoW/Turnstile → conduit_token → SSE → 资产下载）。
// 关联文件:
//
//	llm/transformer/openai/codex/web_image_pow.go
//	llm/transformer/openai/codex/web_image_turnstile.go
//	llm/transformer/openai/codex/web_image_executor.go
//	llm/transformer/openai/codex/image_outbound.go
//
// 注意事项:
//
//	移植自 chatgpt2api services/openai_backend_api.py 的 _stream_picture_conversation 链路。
//	该路径与 /backend-api/codex/images/generations 不同：免费账号在 codex images
//	端点上没有 entitlement（403），但网页对话式生图（picture_v2 hint）可用。
package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

const (
	webImageBaseURL         = "https://chatgpt.com"
	webImageUserAgent       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36 Edg/143.0.0.0"
	webImageClientVersion   = "prod-a194cd50d4416d3c0b47c740f206b12ce60f5887"
	webImageClientBuildNum  = "6708908"
	webImagePollInterval    = 5 * time.Second
	webImagePollInitialWait = 5 * time.Second
	webImagePollTimeout     = 150 * time.Second
	webImageStreamTimeout   = 300 * time.Second
)

var (
	fileServiceIDRe   = regexp.MustCompile(`file-service://([A-Za-z0-9_-]+)`)
	realImageFileIDRe = regexp.MustCompile(`\bfile_00000000[a-f0-9]{24}\b`)
	sedimentIDRe      = regexp.MustCompile(`sediment://([A-Za-z0-9_-]+)`)
	conversationIDRe  = regexp.MustCompile(`"conversation_id"\s*:\s*"([^"]+)"`)
)

// webImageDoer is the subset of pipeline.Executor used for the auxiliary
// upstream calls of the web conversation image flow.
type webImageDoer interface {
	Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error)
}

var _ webImageDoer = (pipeline.Executor)(nil)

type webImageClient struct {
	doer          webImageDoer
	accessToken   string
	base          string
	deviceID      string
	sessionID     string
	userAgent     string
	scriptSources []string
	dataBuild     string
}

func newWebImageClient(doer webImageDoer, accessToken string) *webImageClient {
	return &webImageClient{
		doer:        doer,
		accessToken: accessToken,
		base:        webImageBaseURL,
		deviceID:    uuid.NewString(),
		sessionID:   uuid.NewString(),
		userAgent:   webImageUserAgent,
	}
}

// webImageInput carries the pieces parsed from the transformed Images request
// needed by the conversation flow.
type webImageInput struct {
	Prompt         string
	Model          string
	Size           string
	Quality        string
	OutputFormat   string
	ResponseFormat string
	// References are decoded reference images for edit requests.
	References []webImageRef
}

type webImageRef struct {
	Data     []byte
	MimeType string
	Filename string
	Width    int
	Height   int
	FileID   string // populated after upload
	FileSize int
}

type chatRequirements struct {
	token          string
	proofToken     string
	turnstileToken string
	soToken        string
}

func (c *webImageClient) headers(path string, extra map[string]string) http.Header {
	h := http.Header{
		"User-Agent":                  {c.userAgent},
		"Origin":                      {c.base},
		"Referer":                     {c.base + "/"},
		"Accept-Language":             {"zh-CN,zh;q=0.9,en;q=0.8,en-US;q=0.7"},
		"Cache-Control":               {"no-cache"},
		"Pragma":                      {"no-cache"},
		"Sec-Ch-Ua":                   {`"Microsoft Edge";v="143", "Chromium";v="143", "Not A(Brand";v="24"`},
		"Sec-Ch-Ua-Arch":              {`"x86"`},
		"Sec-Ch-Ua-Bitness":           {`"64"`},
		"Sec-Ch-Ua-Full-Version":      {`"143.0.3650.96"`},
		"Sec-Ch-Ua-Full-Version-List": {`"Microsoft Edge";v="143.0.3650.96", "Chromium";v="143.0.7499.147", "Not A(Brand";v="24.0.0.0"`},
		"Sec-Ch-Ua-Mobile":            {"?0"},
		"Sec-Ch-Ua-Model":             {`""`},
		"Sec-Ch-Ua-Platform":          {`"Windows"`},
		"Sec-Ch-Ua-Platform-Version":  {`"19.0.0"`},
		"Sec-Fetch-Dest":              {"empty"},
		"Sec-Fetch-Mode":              {"cors"},
		"Sec-Fetch-Site":              {"same-origin"},
		"Oai-Device-Id":               {c.deviceID},
		"Oai-Session-Id":              {c.sessionID},
		"Oai-Language":                {"zh-CN"},
		"Oai-Client-Version":          {webImageClientVersion},
		"Oai-Client-Build-Number":     {webImageClientBuildNum},
	}
	if c.accessToken != "" {
		h.Set("Authorization", "Bearer "+c.accessToken)
	}
	h.Set("X-Openai-Target-Path", path)
	h.Set("X-Openai-Target-Route", path)
	for k, v := range extra {
		h.Set(k, v)
	}
	return h
}

func (c *webImageClient) do(ctx context.Context, method, rawURL, path string, headers http.Header, body []byte) (*httpclient.Response, error) {
	return c.doer.Do(ctx, &httpclient.Request{
		Method:      method,
		URL:         rawURL,
		Path:        path,
		Headers:     headers,
		Body:        body,
		RequestType: llm.RequestTypeImage.String(),
	})
}

func (c *webImageClient) doJSON(ctx context.Context, path string, headers http.Header, payload any) (gjson.Result, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return gjson.Result{}, err
	}
	resp, err := c.do(ctx, http.MethodPost, c.base+path, path, headers, body)
	if err != nil {
		return gjson.Result{}, err
	}
	return gjson.ParseBytes(resp.Body), nil
}

func (c *webImageClient) bootstrap(ctx context.Context) error {
	h := http.Header{
		"User-Agent":      {c.userAgent},
		"Accept":          {"text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"},
		"Accept-Language": {"zh-CN,zh;q=0.9,en;q=0.8"},
		"Sec-Fetch-Dest":  {"document"},
		"Sec-Fetch-Mode":  {"navigate"},
		"Sec-Fetch-Site":  {"none"},
		"Sec-Fetch-User":  {"?1"},
		"Oai-Device-Id":   {c.deviceID},
		"Oai-Session-Id":  {c.sessionID},
	}
	resp, err := c.do(ctx, http.MethodGet, c.base+"/", "/", h, nil)
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	c.scriptSources, c.dataBuild = parsePowResources(string(resp.Body))
	if len(c.scriptSources) == 0 {
		c.scriptSources = []string{defaultPowScript}
	}
	return nil
}

func (c *webImageClient) getChatRequirements(ctx context.Context) (*chatRequirements, error) {
	const base = "/backend-api/sentinel/chat-requirements"
	pToken, err := buildLegacyRequirementsToken(c.userAgent, c.scriptSources, c.dataBuild)
	if err != nil {
		return nil, err
	}
	preparePath := base + "/prepare"
	prepare, err := c.doJSON(ctx, preparePath,
		c.headers(preparePath, map[string]string{"Content-Type": "application/json"}),
		map[string]any{"p": pToken})
	if err != nil {
		return nil, fmt.Errorf("chat-requirements prepare: %w", err)
	}
	if prepare.Get("arkose.required").Bool() {
		return nil, fmt.Errorf("chat requirements requires arkose token, which is not implemented")
	}
	req := &chatRequirements{}
	if prepare.Get("proofofwork.required").Bool() {
		req.proofToken, err = solveProofToken(
			prepare.Get("proofofwork.seed").String(),
			prepare.Get("proofofwork.difficulty").String(),
			c.userAgent, c.scriptSources, c.dataBuild, 0)
		if err != nil {
			return nil, err
		}
	}
	if prepare.Get("turnstile.required").Bool() {
		if dx := prepare.Get("turnstile.dx").String(); dx != "" {
			req.turnstileToken = solveTurnstileToken(dx, pToken)
		}
	}
	finalizePath := base + "/finalize"
	fin, err := c.doJSON(ctx, finalizePath,
		c.headers(finalizePath, map[string]string{"Content-Type": "application/json"}),
		map[string]any{
			"prepare_token":   prepare.Get("prepare_token").String(),
			"proof_token":     req.proofToken,
			"turnstile_token": req.turnstileToken,
		})
	if err != nil {
		return nil, fmt.Errorf("chat-requirements finalize: %w", err)
	}
	req.token = fin.Get("token").String()
	req.soToken = fin.Get("so_token").String()
	if req.token == "" {
		return nil, fmt.Errorf("missing chat requirements token: %s", fin.Raw)
	}
	return req, nil
}

func (c *webImageClient) imageHeaders(path string, req *chatRequirements, conduitToken, accept string) http.Header {
	extra := map[string]string{
		"Content-Type": "application/json",
		"Accept":       accept,
	}
	if req != nil {
		extra["Openai-Sentinel-Chat-Requirements-Token"] = req.token
		if req.proofToken != "" {
			extra["Openai-Sentinel-Proof-Token"] = req.proofToken
		}
		if req.turnstileToken != "" {
			extra["Openai-Sentinel-Turnstile-Token"] = req.turnstileToken
		}
		if req.soToken != "" {
			extra["Openai-Sentinel-So-Token"] = req.soToken
		}
	}
	if conduitToken != "" {
		extra["X-Conduit-Token"] = conduitToken
	}
	if accept == "text/event-stream" {
		extra["X-Oai-Turn-Trace-Id"] = uuid.NewString()
	}
	return c.headers(path, extra)
}

// uploadImage pushes one reference image to /backend-api/files, following the
// three-step flow (init → PUT blob → mark uploaded).
func (c *webImageClient) uploadImage(ctx context.Context, ref *webImageRef) error {
	const initPath = "/backend-api/files"
	meta, err := c.doJSON(ctx, initPath,
		c.headers(initPath, map[string]string{"Content-Type": "application/json", "Accept": "application/json"}),
		map[string]any{
			"file_name": ref.Filename,
			"file_size": len(ref.Data),
			"use_case":  "multimodal",
			"width":     ref.Width,
			"height":    ref.Height,
		})
	if err != nil {
		return fmt.Errorf("file init: %w", err)
	}
	uploadURL := meta.Get("upload_url").String()
	fileID := meta.Get("file_id").String()
	if uploadURL == "" || fileID == "" {
		return fmt.Errorf("file init missing upload_url/file_id: %s", meta.Raw[:min(len(meta.Raw), 300)])
	}
	putHeaders := http.Header{
		"Content-Type":    {ref.MimeType},
		"X-Ms-Blob-Type":  {"BlockBlob"},
		"X-Ms-Version":    {"2020-04-08"},
		"Origin":          {c.base},
		"Referer":         {c.base + "/"},
		"User-Agent":      {c.userAgent},
		"Accept":          {"application/json, text/plain, */*"},
		"Accept-Language": {"en-US,en;q=0.8"},
	}
	if _, err := c.do(ctx, http.MethodPut, uploadURL, "", putHeaders, ref.Data); err != nil {
		return fmt.Errorf("blob upload: %w", err)
	}
	donePath := fmt.Sprintf("/backend-api/files/%s/uploaded", fileID)
	if _, err := c.doJSON(ctx, donePath,
		c.headers(donePath, map[string]string{"Content-Type": "application/json", "Accept": "application/json"}),
		map[string]any{}); err != nil {
		return fmt.Errorf("mark uploaded: %w", err)
	}
	ref.FileID = fileID
	ref.FileSize = len(ref.Data)
	return nil
}

func imageModelSlug(model string) string {
	base := model
	if idx := strings.Index(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	if base == "gpt-image-2" {
		return "gpt-5-3"
	}
	return "auto"
}

// buildConversationPrompt appends the Chinese option hints the same way
// chatgpt2api does, so size/quality hints reach the model through the prompt.
func buildConversationPrompt(input *webImageInput) string {
	prompt := strings.TrimSpace(input.Prompt)
	var hints []string
	if input.Size != "" {
		hints = append(hints, fmt.Sprintf("输出图片尺寸为 %s。", input.Size))
	}
	if input.Quality != "" && input.Quality != "auto" {
		hints = append(hints, fmt.Sprintf("输出图片质量为 %s。", input.Quality))
	}
	if input.OutputFormat != "" && input.OutputFormat != "png" {
		hints = append(hints, fmt.Sprintf("生成格式为 %s。", input.OutputFormat))
	}
	if len(hints) > 0 {
		prompt += "\n\n" + strings.Join(hints, "")
	}
	return prompt
}

func (c *webImageClient) prepareImageConversation(ctx context.Context, prompt string, req *chatRequirements, model string) (string, error) {
	const path = "/backend-api/f/conversation/prepare"
	payload := map[string]any{
		"action":                "next",
		"fork_from_shared_post": false,
		"parent_message_id":     uuid.NewString(),
		"model":                 imageModelSlug(model),
		"client_prepare_state":  "success",
		"timezone_offset_min":   -480,
		"timezone":              "Asia/Shanghai",
		"conversation_mode":     map[string]any{"kind": "primary_assistant"},
		"system_hints":          []string{"picture_v2"},
		"partial_query": map[string]any{
			"id":      uuid.NewString(),
			"author":  map[string]any{"role": "user"},
			"content": map[string]any{"content_type": "text", "parts": []string{prompt}},
		},
		"supports_buffering":     true,
		"supported_encodings":    []string{"v1"},
		"client_contextual_info": map[string]any{"app_name": "chatgpt.com"},
	}
	data, err := c.doJSON(ctx, path, c.imageHeaders(path, req, "", "*/*"), payload)
	if err != nil {
		return "", fmt.Errorf("conversation prepare: %w", err)
	}
	token := data.Get("conduit_token").String()
	if token == "" {
		return "", fmt.Errorf("missing conduit_token: %s", data.Raw[:min(len(data.Raw), 300)])
	}
	return token, nil
}

// startImageGeneration POSTs the picture_v2 conversation and returns the raw
// SSE body (read fully; the server closes the stream when the turn ends).
func (c *webImageClient) startImageGeneration(ctx context.Context, prompt string, req *chatRequirements, conduitToken, model string, refs []webImageRef) ([]byte, error) {
	parts := make([]any, 0, len(refs)+1)
	attachments := make([]any, 0, len(refs))
	for _, ref := range refs {
		parts = append(parts, map[string]any{
			"content_type":  "image_asset_pointer",
			"asset_pointer": "file-service://" + ref.FileID,
			"width":         ref.Width,
			"height":        ref.Height,
			"size_bytes":    ref.FileSize,
		})
		attachments = append(attachments, map[string]any{
			"id":       ref.FileID,
			"mimeType": ref.MimeType,
			"name":     ref.Filename,
			"size":     ref.FileSize,
			"width":    ref.Width,
			"height":   ref.Height,
		})
	}
	parts = append(parts, prompt)
	content := map[string]any{"content_type": "text", "parts": []string{prompt}}
	if len(refs) > 0 {
		content = map[string]any{"content_type": "multimodal_text", "parts": parts}
	}
	metadata := map[string]any{
		"developer_mode_connector_ids": []any{},
		"selected_github_repos":        []any{},
		"selected_all_github_repos":    false,
		"system_hints":                 []string{"picture_v2"},
		"serialization_metadata":       map[string]any{"custom_symbol_offsets": []any{}},
	}
	if len(attachments) > 0 {
		metadata["attachments"] = attachments
	}
	payload := map[string]any{
		"action": "next",
		"messages": []any{map[string]any{
			"id":          uuid.NewString(),
			"author":      map[string]any{"role": "user"},
			"create_time": float64(time.Now().UnixMilli()) / 1000,
			"content":     content,
			"metadata":    metadata,
		}},
		"parent_message_id":        uuid.NewString(),
		"model":                    imageModelSlug(model),
		"client_prepare_state":     "sent",
		"timezone_offset_min":      -480,
		"timezone":                 "Asia/Shanghai",
		"conversation_mode":        map[string]any{"kind": "primary_assistant"},
		"enable_message_followups": true,
		"system_hints":             []string{"picture_v2"},
		"supports_buffering":       true,
		"supported_encodings":      []string{"v1"},
		"client_contextual_info": map[string]any{
			"is_dark_mode":      false,
			"time_since_loaded": 1200,
			"page_height":       1072,
			"page_width":        1724,
			"pixel_ratio":       1.2,
			"screen_height":     1440,
			"screen_width":      2560,
			"app_name":          "chatgpt.com",
		},
		"paragen_cot_summary_display_override": "allow",
		"force_parallel_switch":                "auto",
	}
	const path = "/backend-api/f/conversation"
	streamCtx, cancel := context.WithTimeout(ctx, webImageStreamTimeout)
	defer cancel()
	resp, err := c.do(streamCtx, http.MethodPost, c.base+path, path,
		c.imageHeaders(path, req, conduitToken, "text/event-stream"), mustJSON(payload))
	if err != nil {
		return nil, fmt.Errorf("start generation: %w", err)
	}
	return resp.Body, nil
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// scanSSEPayloads walks `data:` lines of an SSE body, returning the
// conversation id and image asset ids found inside tool/image contexts.
// uploadedIDs are excluded (they are reference inputs, not generated outputs).
func scanSSEPayloads(body []byte, uploadedIDs map[string]bool) (conversationID string, fileIDs, sedimentIDs []string) {
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := strings.TrimSpace(string(line[5:]))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		if conversationID == "" {
			if m := conversationIDRe.FindStringSubmatch(payload); len(m) > 1 {
				conversationID = m[1]
			}
		}
		if !isImageAssetPayload(payload) {
			continue
		}
		for _, m := range fileServiceIDRe.FindAllStringSubmatch(payload, -1) {
			if !uploadedIDs[m[1]] {
				fileIDs = appendUnique(fileIDs, m[1])
			}
		}
		for _, m := range realImageFileIDRe.FindAllStringSubmatch(payload, -1) {
			if !uploadedIDs[m[0]] {
				fileIDs = appendUnique(fileIDs, m[0])
			}
		}
		for _, m := range sedimentIDRe.FindAllStringSubmatch(payload, -1) {
			if !uploadedIDs[m[1]] {
				sedimentIDs = appendUnique(sedimentIDs, m[1])
			}
		}
	}
	return conversationID, fileIDs, sedimentIDs
}

// isImageAssetPayload reports whether an SSE payload carries image generation
// output (tool message with asset pointers), rather than a plain text echo of
// the user message.
func isImageAssetPayload(payload string) bool {
	if !strings.Contains(payload, "asset_pointer") &&
		!strings.Contains(payload, "file-service://") &&
		!strings.Contains(payload, "sediment://") {
		return false
	}
	// Restrict to tool/image-gen contexts so user-message echoes of uploaded
	// reference images are not mistaken for outputs.
	return strings.Contains(payload, `"role":"tool"`) ||
		strings.Contains(payload, `"role": "tool"`) ||
		strings.Contains(payload, "image_gen") ||
		strings.Contains(payload, `"content_type":"image_asset_pointer"`) ||
		strings.Contains(payload, `"content_type": "image_asset_pointer"`)
}

func appendUnique(list []string, items ...string) []string {
	for _, item := range items {
		found := false
		for _, existing := range list {
			if existing == item {
				found = true
				break
			}
		}
		if !found {
			list = append(list, item)
		}
	}
	return list
}

// pollConversationFileIDs polls the conversation document until image tool
// records yield file ids, mirroring _poll_image_results.
func (c *webImageClient) pollConversationFileIDs(ctx context.Context, conversationID string, uploadedIDs map[string]bool) ([]string, []string, error) {
	if conversationID == "" {
		return nil, nil, nil
	}
	deadline := time.Now().Add(webImagePollTimeout)
	time.Sleep(webImagePollInitialWait)
	var fileIDs, sedimentIDs []string
	for time.Now().Before(deadline) {
		path := "/backend-api/conversation/" + conversationID
		resp, err := c.do(ctx, http.MethodGet, c.base+path, path,
			c.headers(path, map[string]string{"Accept": "application/json"}), nil)
		if err != nil {
			var httpErr *httpclient.Error
			if !errors.As(err, &httpErr) || httpErr.StatusCode >= 500 {
				return nil, nil, fmt.Errorf("poll conversation: %w", err)
			}
			// 4xx during early poll: keep waiting.
		} else {
			fIDs, sIDs := extractImageToolFileIDs(resp.Body, uploadedIDs)
			fileIDs = appendUnique(fileIDs, fIDs...)
			sedimentIDs = appendUnique(sedimentIDs, sIDs...)
			if len(fileIDs) > 0 || len(sedimentIDs) > 0 {
				return fileIDs, sedimentIDs, nil
			}
		}
		select {
		case <-ctx.Done():
			return fileIDs, sedimentIDs, ctx.Err()
		case <-time.After(webImagePollInterval):
		}
	}
	return fileIDs, sedimentIDs, fmt.Errorf("image poll timeout after %s", webImagePollTimeout)
}

// extractImageToolFileIDs scans the conversation mapping for tool/assistant
// messages carrying image asset pointers.
func extractImageToolFileIDs(body []byte, uploadedIDs map[string]bool) ([]string, []string) {
	var fileIDs, sedimentIDs []string
	mapping := gjson.GetBytes(body, "mapping")
	if !mapping.IsObject() {
		return nil, nil
	}
	mapping.ForEach(func(_, node gjson.Result) bool {
		message := node.Get("message")
		if !message.IsObject() {
			return true
		}
		role := strings.ToLower(message.Get("author.role").String())
		if role != "tool" && role != "assistant" {
			return true
		}
		meta := message.Get("metadata")
		content := message.Get("content")
		blob := meta.Raw + content.Raw
		isImageGen := meta.Get("async_task_type").String() == "image_gen"
		hasPointer := strings.Contains(blob, "image_asset_pointer") ||
			strings.Contains(blob, "file-service://") || strings.Contains(blob, "sediment://")
		if !isImageGen && !hasPointer {
			return true
		}
		for _, m := range fileServiceIDRe.FindAllStringSubmatch(blob, -1) {
			if !uploadedIDs[m[1]] {
				fileIDs = appendUnique(fileIDs, m[1])
			}
		}
		for _, m := range realImageFileIDRe.FindAllStringSubmatch(blob, -1) {
			if !uploadedIDs[m[0]] {
				fileIDs = appendUnique(fileIDs, m[0])
			}
		}
		for _, m := range sedimentIDRe.FindAllStringSubmatch(blob, -1) {
			if !uploadedIDs[m[1]] {
				sedimentIDs = appendUnique(sedimentIDs, m[1])
			}
		}
		return true
	})
	return fileIDs, sedimentIDs
}

func (c *webImageClient) fileDownloadURL(ctx context.Context, fileID string) (string, error) {
	path := fmt.Sprintf("/backend-api/files/%s/download", fileID)
	data, err := func() (gjson.Result, error) {
		resp, err := c.do(ctx, http.MethodGet, c.base+path, path,
			c.headers(path, map[string]string{"Accept": "application/json"}), nil)
		if err != nil {
			return gjson.Result{}, err
		}
		return gjson.ParseBytes(resp.Body), nil
	}()
	if err != nil {
		return "", err
	}
	return firstNonEmpty(data.Get("download_url").String(), data.Get("url").String()), nil
}

func (c *webImageClient) attachmentDownloadURL(ctx context.Context, conversationID, attachmentID string) (string, error) {
	path := fmt.Sprintf("/backend-api/conversation/%s/attachment/%s/download", conversationID, attachmentID)
	resp, err := c.do(ctx, http.MethodGet, c.base+path, path,
		c.headers(path, map[string]string{"Accept": "application/json"}), nil)
	if err != nil {
		return "", err
	}
	data := gjson.ParseBytes(resp.Body)
	return firstNonEmpty(data.Get("download_url").String(), data.Get("url").String()), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// downloadAsset fetches a resolved URL. Signed asset URLs (external hosts)
// carry their own credentials so no Authorization header is attached.
func (c *webImageClient) downloadAsset(ctx context.Context, rawURL string) ([]byte, error) {
	h := http.Header{"User-Agent": {c.userAgent}}
	if strings.HasPrefix(rawURL, c.base) {
		path := strings.TrimPrefix(rawURL, c.base)
		h = c.headers(path, nil)
	}
	resp, err := c.do(ctx, http.MethodGet, rawURL, "", h, nil)
	if err != nil {
		return nil, err
	}
	if len(resp.Body) == 0 {
		return nil, fmt.Errorf("image download returned an empty response")
	}
	return resp.Body, nil
}

// generateImages executes the full web conversation image flow and returns an
// OpenAI Images API compatible response body.
func (c *webImageClient) generateImages(ctx context.Context, input *webImageInput) ([]byte, error) {
	// 1. Upload reference images (edit flow).
	uploadedIDs := map[string]bool{}
	for i := range input.References {
		if err := c.uploadImage(ctx, &input.References[i]); err != nil {
			return nil, err
		}
		uploadedIDs[input.References[i].FileID] = true
	}
	// 2. Bootstrap → sentinel requirements → conduit token.
	if err := c.bootstrap(ctx); err != nil {
		return nil, err
	}
	req, err := c.getChatRequirements(ctx)
	if err != nil {
		return nil, err
	}
	prompt := buildConversationPrompt(input)
	conduitToken, err := c.prepareImageConversation(ctx, prompt, req, input.Model)
	if err != nil {
		return nil, err
	}
	// 3. Fire the picture_v2 conversation SSE.
	sseBody, err := c.startImageGeneration(ctx, prompt, req, conduitToken, input.Model, input.References)
	if err != nil {
		return nil, err
	}
	conversationID, fileIDs, sedimentIDs := scanSSEPayloads(sseBody, uploadedIDs)
	// 4. Poll the conversation document until file ids surface.
	fIDs, sIDs, err := c.pollConversationFileIDs(ctx, conversationID, uploadedIDs)
	fileIDs = appendUnique(fileIDs, fIDs...)
	sedimentIDs = appendUnique(sedimentIDs, sIDs...)
	if err != nil && len(fileIDs) == 0 && len(sedimentIDs) == 0 {
		return nil, err
	}
	if len(fileIDs) == 0 && len(sedimentIDs) == 0 {
		return nil, fmt.Errorf("no image assets found in conversation %s", conversationID)
	}
	// 5. Resolve download URLs.
	var urls []string
	for _, fileID := range fileIDs {
		if fileID == "file_upload" {
			continue
		}
		u, err := c.fileDownloadURL(ctx, fileID)
		if err != nil || u == "" {
			continue
		}
		urls = appendUnique(urls, u)
	}
	for _, sedimentID := range sedimentIDs {
		if conversationID == "" {
			break
		}
		u, err := c.attachmentDownloadURL(ctx, conversationID, sedimentID)
		if err != nil || u == "" {
			continue
		}
		urls = appendUnique(urls, u)
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("failed to resolve any image download URL")
	}
	// 6. Compose the Images response.
	type imageDatum struct {
		B64 string `json:"b64_json,omitempty"`
		URL string `json:"url,omitempty"`
	}
	var data []imageDatum
	if input.ResponseFormat == "url" {
		for _, u := range urls {
			data = append(data, imageDatum{URL: u})
		}
	} else {
		for _, u := range urls {
			blob, err := c.downloadAsset(ctx, u)
			if err != nil {
				return nil, fmt.Errorf("image download: %w", err)
			}
			data = append(data, imageDatum{B64: base64.StdEncoding.EncodeToString(blob)})
		}
	}
	out, err := json.Marshal(map[string]any{
		"created": time.Now().Unix(),
		"data":    data,
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// decodeWebImageRef validates and decodes a reference image payload, filling in
// dimensions for the upload metadata.
func decodeWebImageRef(idx int, data []byte, mime string) (*webImageRef, error) {
	if len(data) == 0 || len(data) > 12*1024*1024 {
		return nil, fmt.Errorf("reference image %d must be 1B-12MB", idx+1)
	}
	if mime == "" {
		mime = http.DetectContentType(data)
	}
	switch mime {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return nil, fmt.Errorf("reference image %d: only PNG/JPEG/WebP supported, got %s", idx+1, mime)
	}
	w, h, err := imageDimensions(data)
	if err != nil || w <= 0 || h <= 0 {
		w, h = 1024, 1024
	}
	ext := strings.TrimPrefix(mime, "image/")
	if ext == "jpeg" {
		ext = "jpg"
	}
	return &webImageRef{
		Data:     data,
		MimeType: mime,
		Filename: fmt.Sprintf("reference-%d.%s", idx+1, ext),
		Width:    w,
		Height:   h,
	}, nil
}

func imageDimensions(data []byte) (int, int, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err == nil {
		return cfg.Width, cfg.Height, nil
	}
	// WebP is not supported by image.DecodeConfig; parse the RIFF header.
	if w, h, ok := webpDimensions(data); ok {
		return w, h, nil
	}
	return 0, 0, err
}

// webpDimensions extracts canvas size from a WebP RIFF container
// (VP8X, VP8L and lossy VP8 variants).
func webpDimensions(data []byte) (int, int, bool) {
	if len(data) < 30 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	off := 12
	for off+8 <= len(data) {
		fourcc := string(data[off : off+4])
		size := int(binary32(data[off+4 : off+8]))
		payload := data[off+8:]
		switch fourcc {
		case "VP8X":
			if len(payload) >= 10 {
				w := int(payload[4]) | int(payload[5])<<8 | int(payload[6])<<16
				h := int(payload[7]) | int(payload[8])<<8 | int(payload[9])<<16
				return w + 1, h + 1, true
			}
		case "VP8L":
			if len(payload) >= 5 && payload[0] == 0x2f {
				bits := binary32(payload[1:5])
				w := int(bits&0x3fff) + 1
				h := int((bits>>14)&0x3fff) + 1
				return w, h, true
			}
		case "VP8 ":
			if len(payload) >= 10 && payload[3] == 0x9d && payload[4] == 0x01 && payload[5] == 0x2a {
				w := int(payload[6]) | int(payload[7]&0x3f)<<8
				h := int(payload[8]) | int(payload[9]&0x3f)<<8
				return w, h, true
			}
		}
		off += 8 + size + (size & 1)
	}
	return 0, 0, false
}

func binary32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
