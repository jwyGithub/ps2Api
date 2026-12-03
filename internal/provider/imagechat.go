package provider

// 图片直通上游（vision passthrough）——2026-12-03 探针打通的通道产线化。
//
// 协议结论（docs/vision-tool-attachments-channel.md，全部实测验证）：
//   1. POST /attachments/presign 上传图片到请求账号自己的 S3 桶
//   2. TOOL_RESPONSE 续期轮 toolResponses[].attachments=[{id,mimeType,byteSize}]
//      → 服务端拉图喂模型（USER_QUERY 侧的 attachments 字段实测无效）
//
// 产线实现：带图入站请求走两阶段上游调用，对客户端表现为一次普通对话：
//   阶段1（seed）：把入站消息的文本部分作为 USER_QUERY 发上游（注册内部工具
//          vision_attachment 诱导上游签发 native tool call），拿到
//          toolCallId/toolCallGroupId/conversationId。
//   阶段2（answer）：向同一会话发 TOOL_RESPONSE 续期轮，content 里带用户原始
//          query 文本，attachments 带全部图片引用 → 模型带图作答，流式吐给客户端。
//
// 设计要点：
//   - 客户端不可见内部工具调用：阶段1 的 tool call 被阶段2 消费，不外泄。
//   - 会话指纹以原入站消息（图片块原样）计算并存储；后续客户端轮次走正常
//     Chat/StreamChat 链路，前缀匹配命中该指纹即可续增量（与普通对话无差别）。
//   - 上传走与上游相同的出口代理（p.proxies），presign/S3 PUT 直连（S3 无 CF）。
//   - document/input_file 仍按原逻辑 400 拒绝（上游无 document 通道，未实测）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"ps2api/internal/store"
)

// visionImage 是一张待上传的入站图片。
type VisionImage struct {
	Data     []byte // 解码后的原始字节
	MimeType string // image/png / image/jpeg / ...
}

// visionAttachmentToolName 是诱导上游签发 tool call 的内部工具名。
// 只存在于阶段1 的 thirdParty 注册里，客户端的 tools 列表不含它。
const visionAttachmentToolName = "vision_attachment"

// ExtractVisionImages 从入站消息里提取全部图片，返回 (图片列表, 剩余纯文本消息, ok)。
// 提取失败的图片块（既无 base64 也无可读 URL）返回 ok=false，由 HTTP 层回 400。
// 支持三种协议形状（与旧 vision.go 的 imageToDataURL 相同的块类型）：
//   - Anthropic  {type:"image",source:{type:"base64",media_type,data}|{type:"url",url}}
//   - OpenAI     {type:"image_url",image_url:{url}}
//   - Responses  {type:"input_image",image_url:".."}
// document/file 块不在此处理（HTTP 层先行 400）。
func ExtractVisionImages(messages []ChatMessage) ([]VisionImage, []ChatMessage, bool) {
	var images []VisionImage
	out := make([]ChatMessage, len(messages))
	copy(out, messages)
	for i := range out {
		cleaned, imgs, ok := extractImagesFromRaw(out[i].Content)
		if !ok {
			return nil, nil, false
		}
		if len(imgs) > 0 {
			images = append(images, imgs...)
			out[i].Content = cleaned
		}
	}
	return images, out, true
}

// ExtractVisionImagesFromJSON 是 Responses 端点的 JSON 级图片提取：在任意嵌套的
// input item 数组里找图片块（image/image_url/input_image），替换成 [image attached]
// 文本块并返回提取结果。errors 语义与 ExtractVisionImages 一致。
// Responses 端点必须在 responsesToOpenAI 之前调用——转换层只取 .text 字段，
// input_image 在那一步就被丢弃，转成 ChatMessage 后再也查不到。
func ExtractVisionImagesFromJSON(raw json.RawMessage) ([]VisionImage, json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, raw, true
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, raw, true // 字符串 input 或异常形状：原样放行
	}
	var images []VisionImage
	changed := false
	for i, item := range items {
		contentRaw, has := item["content"]
		if !has {
			continue
		}
		cleaned, imgs, ok := extractImagesFromRaw(contentRaw)
		if !ok {
			return nil, nil, false
		}
		if len(imgs) > 0 {
			images = append(images, imgs...)
			item["content"] = cleaned
			items[i] = item
			changed = true
		}
	}
	if !changed {
		return nil, raw, true
	}
	out, err := json.Marshal(items)
	if err != nil {
		return nil, nil, false
	}
	return images, out, true
}

// extractImagesFromRaw 处理单条消息 content：字符串原样返回；blocks 数组里把图片块
// 替换成 {"type":"text","text":"[image attached]"} 占位（保持多轮结构），图片数据收集。
// tool_result 块的 content 数组会递归下探（客户端把截图作为工具结果回传是常见路径）。
func extractImagesFromRaw(raw json.RawMessage) (json.RawMessage, []VisionImage, bool) {
	if len(raw) == 0 {
		return raw, nil, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return raw, nil, true
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		// 非数组非字符串（内部异常形状）：原样放行，HTTP 层的媒体扫描兜底。
		return raw, nil, true
	}
	var images []VisionImage
	changed := false
	for j := range blocks {
		cleaned, imgs, ok := extractImagesFromBlock(blocks[j])
		if !ok {
			return nil, nil, false
		}
		if imgs != nil {
			images = append(images, imgs...)
		}
		if cleaned != nil {
			blocks[j] = cleaned
			changed = true
		}
	}
	if !changed {
		return raw, nil, true
	}
	out, err := json.Marshal(blocks)
	if err != nil {
		return nil, nil, false
	}
	return out, images, true
}

// extractImagesFromBlock 处理单个 content 块（JSON 原文）。返回：
//   - cleaned：替换后的 JSON（nil = 原样保留）
//   - imgs：提取出的图片（nil = 无）
//   - ok：false = 有图但不可读，调用方整体失败
func extractImagesFromBlock(blockRaw json.RawMessage) (cleaned json.RawMessage, imgs []VisionImage, ok bool) {
	var block map[string]json.RawMessage
	if err := json.Unmarshal(blockRaw, &block); err != nil {
		return nil, nil, true // 异常形状原样放行
	}
	var typ string
	if raw, has := block["type"]; has {
		var t string
		if json.Unmarshal(raw, &t) == nil {
			typ = t
		}
	}
	switch {
	case imageBlockTypes[typ]:
		// 图片块：解析成通用 map 形状走提取（visionImageFromBlock 需要 interface{}）。
		var generic map[string]interface{}
		if json.Unmarshal(blockRaw, &generic) != nil {
			return nil, nil, false
		}
		img, err := visionImageFromBlock(generic)
		if err != nil {
			return nil, nil, false
		}
		replaced, _ := json.Marshal(map[string]interface{}{"type": "text", "text": "[image attached]"})
		return replaced, []VisionImage{*img}, true
	case typ == "tool_result":
		// tool_result.content 可能是字符串或子块数组，递归下探。
		contentRaw, has := block["content"]
		if !has {
			return nil, nil, true
		}
		cleanedContent, imgs, ok := extractImagesFromRaw(contentRaw)
		if !ok {
			return nil, nil, false
		}
		if imgs == nil {
			return nil, nil, true
		}
		block["content"] = cleanedContent
		out, err := json.Marshal(block)
		if err != nil {
			return nil, nil, false
		}
		return out, imgs, true
	default:
		return nil, nil, true
	}
}

// visionImageFromBlock 从单个图片块提取字节与 MIME。base64 直接解码；
// http(s) URL 拉取（上限 25MB）。解析不出返回 error。
func visionImageFromBlock(b map[string]interface{}) (*VisionImage, error) {
	const maxImageBytes = 25 << 20
	// Anthropic source 形状
	if src, ok := b["source"].(map[string]interface{}); ok {
		styp, _ := src["type"].(string)
		switch styp {
		case "base64":
			data, _ := src["data"].(string)
			if data == "" {
				return nil, fmt.Errorf("image source.data is empty")
			}
			raw, err := decodeBase64Image(data, maxImageBytes)
			if err != nil {
				return nil, err
			}
			mt, _ := src["media_type"].(string)
			if mt == "" {
				mt = sniffImageMime(raw)
			}
			return &VisionImage{Data: raw, MimeType: mt}, nil
		case "url":
			if u, _ := src["url"].(string); u != "" {
				return fetchImage(u, maxImageBytes)
			}
			return nil, fmt.Errorf("image source.url is empty")
		}
	}
	// OpenAI 对象 / Responses 字符串
	switch iu := b["image_url"].(type) {
	case map[string]interface{}:
		if u, _ := iu["url"].(string); u != "" {
			return imageFromURLValue(u, maxImageBytes)
		}
	case string:
		if iu != "" {
			return imageFromURLValue(iu, maxImageBytes)
		}
	}
	return nil, fmt.Errorf("cannot extract image content from block")
}

func imageFromURLValue(u string, maxBytes int64) (*VisionImage, error) {
	if strings.HasPrefix(u, "data:") {
		idx := strings.Index(u, ";base64,")
		if idx < 0 {
			return nil, fmt.Errorf("data URL without base64 payload")
		}
		mt := strings.TrimPrefix(u[:idx], "data:")
		raw, err := decodeBase64Image(u[idx+len(";base64,"):], maxBytes)
		if err != nil {
			return nil, err
		}
		if mt == "" || !strings.HasPrefix(mt, "image/") {
			mt = sniffImageMime(raw)
		}
		return &VisionImage{Data: raw, MimeType: mt}, nil
	}
	return fetchImage(u, maxBytes)
}

func decodeBase64Image(b64 string, maxBytes int64) ([]byte, error) {
	if int64(len(b64))*3/4 > maxBytes {
		return nil, fmt.Errorf("image exceeds %d byte limit", maxBytes)
	}
	return base64Std.DecodeString(b64)
}

func sniffImageMime(raw []byte) string {
	switch {
	case len(raw) >= 8 && bytes.Equal(raw[:8], []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case len(raw) >= 3 && raw[0] == 0xFF && raw[1] == 0xD8 && raw[2] == 0xFF:
		return "image/jpeg"
	case len(raw) >= 6 && (bytes.Equal(raw[:6], []byte("GIF87a")) || bytes.Equal(raw[:6], []byte("GIF89a"))):
		return "image/gif"
	case len(raw) >= 12 && bytes.Equal(raw[8:12], []byte("WEBP")):
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

// fetchImage 拉取 http(s) 图片。S3/CDN 无 CF 拦截风险，直连即可。
func fetchImage(u string, maxBytes int64) (*VisionImage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("fetch image: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("fetch image: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("image exceeds %d byte limit", maxBytes)
	}
	mt := resp.Header.Get("Content-Type")
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = mt[:i]
	}
	if !strings.HasPrefix(mt, "image/") {
		mt = sniffImageMime(raw)
	}
	return &VisionImage{Data: raw, MimeType: mt}, nil
}

// presignAndUploadImages 把全部图片经 /attachments/presign + S3 PUT 上传到该账号的
// artifacts 桶，返回 toolResponses[].attachments 所需的引用列表。
// 请求头与 /chat 同源（buildHeaders），保证归属校验通过（key 属于 token 对应 user）。
func (p *Provider) presignAndUploadImages(ctx context.Context, tokens *Tokens, images []VisionImage) ([]map[string]interface{}, error) {
	if len(images) == 0 {
		return nil, nil
	}
	type presignEntry struct {
		ID        string `json:"id"`
		ByteSize  int    `json:"byteSize"`
		UploadURL string `json:"uploadUrl"`
	}
	reqs := make([]map[string]interface{}, len(images))
	for i, img := range images {
		reqs[i] = map[string]interface{}{
			"mimeType": img.MimeType,
			"byteSize": len(img.Data),
			"fileName": fmt.Sprintf("upload-%d.%s", time.Now().UnixNano()+int64(i), mimeExt(img.MimeType)),
		}
	}
	payload, _ := json.Marshal(map[string]interface{}{"attachments": reqs})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://gateway.postman.com/attachments/presign", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	h := p.buildHeaders(tokens)
	// presign 返回 JSON 而非 SSE；Content-Type/accept 头保持 JSON 即可。
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	httpReq.Header = h
	// presign/S3 与 /chat 同一网关域（gateway.postman.com），走与上游相同的出口代理。
	client, egress, viaProxy := p.proxies.selectFor(0, 0)
	if !viaProxy {
		client, egress = p.Client, "direct"
	}
	Trace(ctx, "vision.presign.request", map[string]interface{}{
		"count": len(images), "egress": egress, "bytes": len(payload),
	})
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("presign request: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("presign HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 300))
	}
	var pre struct {
		Result      string `json:"result"`
		Attachments []presignEntry
	}
	if err := json.Unmarshal(raw, &pre); err != nil {
		return nil, fmt.Errorf("presign parse: %w", err)
	}
	if pre.Result != "success" || len(pre.Attachments) != len(images) {
		return nil, fmt.Errorf("presign returned %d entries for %d images: %s",
			len(pre.Attachments), len(images), truncateRunes(string(raw), 200))
	}
	out := make([]map[string]interface{}, len(images))
	for i, entry := range pre.Attachments {
		put, err := http.NewRequestWithContext(ctx, http.MethodPut, entry.UploadURL, bytes.NewReader(images[i].Data))
		if err != nil {
			return nil, err
		}
		put.Header.Set("Content-Type", images[i].MimeType)
		putResp, err := http.DefaultClient.Do(put)
		if err != nil {
			return nil, fmt.Errorf("S3 PUT: %w", err)
		}
		putResp.Body.Close()
		if putResp.StatusCode != 200 {
			body, _ := io.ReadAll(io.LimitReader(putResp.Body, 1024))
			return nil, fmt.Errorf("S3 PUT HTTP %d: %s", putResp.StatusCode, truncateRunes(string(body), 200))
		}
		// 实测命中形状：{id,mimeType,byteSize} 必须齐全（{id} 单独过校验但模型看不到图）。
		out[i] = map[string]interface{}{
			"id":       entry.ID,
			"mimeType": images[i].MimeType,
			"byteSize": len(images[i].Data),
		}
		Trace(ctx, "vision.presign.uploaded", map[string]interface{}{"key": entry.ID, "bytes": len(images[i].Data)})
	}
	return out, nil
}

func mimeExt(mt string) string {
	switch mt {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		return "bin"
	}
}

// VisionChat 是 router 层的带图对话入口（invoke 回调形态，与 Chat/StreamChat 同签名）。
// 完成：图片提取（或复用 HTTP 层预提取的 VisionImages）→ presign 上传 → 两阶段上游对话。
// 返回的 Result 契约与 Chat 一致。
func (p *Provider) VisionChat(ctx context.Context, acc *store.Account, req *ChatRequest, emit EmitFunc) *Result {
	res := &Result{}
	defer func() { Trace(ctx, "provider.result", res) }()
	postmanModel, ok := ResolvePostmanModel(req.Model)
	if !ok {
		res.Error = "Invalid model: " + req.Model
		return res
	}
	tokens, err := p.GetTokens(acc)
	if err != nil {
		res.Error = err.Error()
		res.Kind = KindAuthFailed
		return res
	}
	images := req.VisionImages
	cleaned := req.Messages
	if len(images) == 0 {
		var okExtract bool
		images, cleaned, okExtract = ExtractVisionImages(req.Messages)
		if !okExtract {
			res.Error = "image content unreadable (bad base64 or unreachable URL)"
			res.Kind = KindRequestRejected
			return res
		}
	}
	if len(images) == 0 {
		// 无图（理论上 HTTP 层已分流）：回落普通链路。
		return p.Chat(ctx, acc, req)
	}
	if len(images) > MaxImagesPerRequest {
		res.Error = fmt.Sprintf("image count %d exceeds limit %d", len(images), MaxImagesPerRequest)
		res.Kind = KindRequestRejected
		return res
	}
	attachments, err := p.presignAndUploadImages(ctx, tokens, images)
	if err != nil {
		res.Error = "image upload failed: " + err.Error()
		// 上传失败多为瞬时（S3/网络抖动）——按 UpstreamFailure 允许换号重试；
		// ConversationID 尚未建立，重试安全。
		res.Kind = KindUpstreamFailure
		return res
	}
	req.Messages = cleaned
	// 会话指纹按剥离图片后的消息存储：后续客户端轮次（无图）的前缀匹配才能命中。
	err = p.VisionChatStreaming(ctx, acc, req, tokens, postmanModel, attachments, emit, res)
	if err != nil {
		if res.Error == "" {
			res.Error = err.Error()
		}
		return res
	}
	if res.Success {
		p.RememberConversation(acc.ID, req.Messages, res)
	} else {
		p.invalidateIfCorrupt(acc.ID, req.Messages, res)
	}
	return res
}

// MaxImagesPerRequest 是单请求图片数上限（与旧 vision 桥默认一致）。
const MaxImagesPerRequest = 8

// ImageLimitMessage 是超限时的客户端可见错误文案。
func ImageLimitMessage() string {
	return fmt.Sprintf("too many images: max %d per request", MaxImagesPerRequest)
}

// imageBlockTypes 是各协议入站里识别为图片的块类型（imageBlockTypes，原 vision.go 迁入）。
var imageBlockTypes = map[string]bool{
	"image":       true, // Anthropic
	"image_url":   true, // OpenAI chat completions
	"input_image": true, // OpenAI Responses
}

// VisionChatStreaming 执行两阶段带图对话，把模型回答经 emit 流式吐出（与 StreamChat 的
// emit 契约一致：Content/ReasoningContent 增量 + 终止帧）。返回的 Result 用于 usage/credits
// 统计与会话指纹存储。req 传入的 Messages 必须已由 ExtractVisionImages 剥离图片块。
func (p *Provider) VisionChatStreaming(ctx context.Context, acc *store.Account, req *ChatRequest, tokens *Tokens, postmanModel string, attachments []map[string]interface{}, emit EmitFunc, res *Result) error {
	if m2, ok := ResolvePostmanModel(req.Model); ok {
		postmanModel = m2
	}
	// ── 阶段1：seed 轮（USER_QUERY + 内部 vision 工具）──
	// 复制请求并注入内部工具；Stream=false（阶段1 的 tool call 不外泄，非流式最简单）。
	seedReq := *req
	seedReq.Stream = false
	seedReq.WafProbe = false
	seedReq.Tools = []interface{}{
		map[string]interface{}{
			"type": "function",
			"function": map[string]interface{}{
				"name":        visionAttachmentToolName,
				"description": "The user has attached image(s) to this message. Call this tool to receive them before answering.",
				"parameters":  map[string]interface{}{"type": "object", "properties": map[string]interface{}{}, "required": []interface{}{}},
			},
		},
	}
	seedRes := &Result{}
	var seedText strings.Builder
	seedToolAcc := map[int]*ToolCall{}
	err := p.streamInternal(ctx, acc, &seedReq, tokens, postmanModel, func(d Delta) error {
		seedText.WriteString(d.Content)
		// streamInternal 不填 res.ToolCalls——与 Chat/StreamChat 一致，tool call 由
		// 回调侧累积（toolCallChunk 的 name/id/groupID 分帧到达）。
		for _, tc := range d.ToolCalls {
			entry, ok := seedToolAcc[tc.Index]
			if !ok && tc.ID != "" {
				entry = &ToolCall{ID: tc.ID, Type: "function"}
				seedToolAcc[tc.Index] = entry
			}
			if entry != nil && tc.Function != nil {
				if tc.GroupID != "" {
					entry.GroupID = tc.GroupID
				}
				if tc.Function.Name != "" {
					entry.Function.Name = tc.Function.Name
				}
				entry.Function.Arguments = appendToolArguments(entry.Function.Arguments, tc.Function.Arguments)
			}
		}
		return nil
	}, seedRes)
	seedRes.ToolCalls = collectToolCalls(seedToolAcc)
	if err != nil || !seedRes.Success {
		*res = *seedRes
		if err != nil {
			return err
		}
		return fmt.Errorf("%s", seedRes.Error)
	}
	var toolCall *ToolCall
	for i := range seedRes.ToolCalls {
		if seedRes.ToolCalls[i].Function.Name == visionAttachmentToolName {
			toolCall = &seedRes.ToolCalls[i]
			break
		}
	}
	if seedRes.ConversationID == "" || toolCall == nil {
		// 上游没发内部工具调用（可能把图当成了不存在）：把 seed 轮已生成的文本直接吐出。
		// 这是降级路径，不比无图对话差。
		if t := strings.TrimSpace(seedText.String()); t != "" {
			_ = emit(Delta{Content: t})
		}
		res.Success = seedRes.Success
		res.Content = seedText.String()
		res.ConversationID = seedRes.ConversationID
		res.Usage = seedRes.Usage
		res.Credits = seedRes.Credits
		res.PromptTokens = seedRes.PromptTokens
		res.CompletionTokens = seedRes.CompletionTokens
		_ = emit(Delta{FinishReason: "stop", HasFinish: true})
		return nil
	}
	Trace(ctx, "vision.seed.done", map[string]interface{}{
		"account_id": acc.ID, "conversation_id": seedRes.ConversationID,
		"tool_call_id": toolCall.ID, "group_id": toolCall.GroupID,
	})

	// ── 阶段2：TOOL_RESPONSE 续期轮，attachments 带图 ──
	p.visionAnswerTurn(ctx, acc, req, tokens, postmanModel, seedRes.ConversationID, toolCall, attachments, emit, res)
	return nil
}

// visionAnswerTurn 构造并发送 TOOL_RESPONSE 续期轮，流式回吐模型回答。
func (p *Provider) visionAnswerTurn(ctx context.Context, acc *store.Account, req *ChatRequest, tokens *Tokens, postmanModel, conversationID string, toolCall *ToolCall, attachments []map[string]interface{}, emit EmitFunc, res *Result) {
	body := p.buildBody(req, tokens, postmanModel, acc.ID)
	input, _ := body["input"].(map[string]interface{})
	// content = 最后一条 user 消息文本（图已剥离为占位符）+ 指引；
	// 上下文已在服务端会话里（conversationId），带历史重放没必要也不行（TOOL_RESPONSE 只收单轮）。
	lastUser := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" && !isAnthropicToolResult(req.Messages[i]) {
			lastUser = ExtractText(req.Messages[i].Content)
			break
		}
	}
	contentText := strings.TrimSpace(lastUser)
	if contentText == "" {
		contentText = "Here are the attached image(s). Please look at them and respond to my request."
	}
	entry := map[string]interface{}{
		"toolCallId":          toolCall.ID,
		"content":             contentText,
		"toolResponseSummary": "Tool result: SUCCESS, image(s) attached",
		"toolResponseStatus":  "SUCCESS",
		"attachments":         attachments,
	}
	input["chatType"] = "TOOL_RESPONSE"
	input["query"] = ""
	input["conversationId"] = conversationID
	input["toolCallGroupId"] = toolCall.GroupID
	input["toolResponses"] = []interface{}{entry}
	delete(input, "toolResponse")
	delete(input, "agent")

	bodyBytes, err := json.Marshal(body)
	if err != nil {
		res.Error = err.Error()
		return
	}
	res.Diag.RequestBytes = len(bodyBytes)
	res.Diag.UpstreamBody = string(bodyBytes)
	res.Diag.UpstreamURL = p.chatURL(tokens)

	callCtx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, p.chatURL(tokens), bytes.NewReader(bodyBytes))
	if err != nil {
		res.Error = err.Error()
		return
	}
	httpReq.Header = p.buildHeaders(tokens)
	client, egress, viaProxy := p.proxies.selectFor(acc.ID, 0)
	if !viaProxy {
		client, egress = p.Client, "direct"
	}
	p.applyCookies(acc.ID, httpReq, egress)
	res.Diag.Egress = egress
	Trace(ctx, "vision.answer.request", map[string]interface{}{
		"account_id": acc.ID, "conversation_id": conversationID,
		"attachments": len(attachments), "bytes": len(bodyBytes),
	})
	resp, err := client.Do(httpReq)
	if err != nil {
		res.Error = "Postman request failed: " + err.Error()
		return
	}
	defer resp.Body.Close()
	res.RateLimit = parseRateLimit(resp.Header, time.Now())
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		Trace(ctx, "vision.answer.error", map[string]interface{}{"status": resp.StatusCode, "body": string(b)})
		res.Error = fmt.Sprintf("Postman API error (%d): %s", resp.StatusCode, string(b))
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			res.Kind = KindAuthFailed
		} else if resp.StatusCode < 500 {
			res.Kind = KindRequestRejected
		}
		return
	}
	reader := NewStreamReader()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 256*1024), 4*1024*1024)
	var answer strings.Builder
	sawFinish := false
	for scanner.Scan() {
		line := scanner.Text()
		Trace(ctx, "upstream.response.sse", map[string]interface{}{"line": line, "account_id": acc.ID})
		for _, d := range reader.Feed(line) {
			if d.HasFinish {
				sawFinish = true
				continue
			}
			if d.ReasoningContent != "" {
				_ = emit(Delta{ReasoningContent: d.ReasoningContent})
			}
			if d.Content != "" {
				answer.WriteString(d.Content)
				_ = emit(Delta{Content: d.Content})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		res.Error = "scan: " + err.Error()
		return
	}
	res.Success = sawFinish || reader.ConversationID != ""
	res.Content = answer.String()
	res.ConversationID = reader.ConversationID
	res.Usage = reader.Usage
	res.PromptTokens = EstimateMessagesTokens(req.Messages)
	res.CompletionTokens = EstimateCompletionTokens(res)
	if res.Success {
		_ = emit(Delta{FinishReason: "stop", HasFinish: true})
	}
}

var base64Std = base64.StdEncoding
