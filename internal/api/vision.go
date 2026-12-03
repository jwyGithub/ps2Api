package api

import (
	"net/http"

	"ps2api/internal/provider"
)

// 图片直通（vision passthrough）HTTP 层装配。
// 协议依据与两阶段流程见 provider/imagechat.go 顶部注释与
// docs/vision-tool-attachments-channel.md。旧「外接视觉模型」桥已整体移除：
// 入站图片不再外呼第三方识别，而是 presign 上传到请求账号自己的
// artifacts 桶，经 TOOL_RESPONSE 轮 toolResponses[].attachments 透传给原模型。
//
// 实现方式：检测到图片块时置 req.VisionPassthrough=true 并把预提取的图片挂
// req.VisionImages；Chat/StreamChat 入口按该 flag 分流到两阶段 VisionChat，
// 因此各协议 handler 的流式/非流式包装（SSE 契约、错误体形状）零改动。

// visionErrorf 是各协议错误响应函数的适配签名（anthropicError 原生匹配；
// openAIError 带 variadic code，调用方包一层）。
type visionErrorf func(w http.ResponseWriter, status int, msg, typ string)

// prepareVisionRequest 检测 req.Messages 里的图片块：全部可提取时置 passthrough
// flag 并返回 true（调用方继续正常链路）；存在不可读图片时回 400 并返回 false。
// 无图请求原样返回 true、不置 flag（行为与从前完全一致）。
func (s *Server) prepareVisionRequest(w http.ResponseWriter, r *http.Request, req *provider.ChatRequest, errorf visionErrorf) bool {
	images, cleaned, ok := provider.ExtractVisionImages(req.Messages)
	if len(images) == 0 && ok {
		return true // 无图，走普通链路
	}
	if !ok {
		provider.Trace(r.Context(), "client.unsupported_media", map[string]interface{}{"kind": "image"})
		errorf(w, 400, "图片内容无法读取（base64 解码失败或 URL 不可达）", "invalid_request_error")
		return false
	}
	if len(images) > provider.MaxImagesPerRequest {
		errorf(w, 400, provider.ImageLimitMessage(), "invalid_request_error")
		return false
	}
	req.VisionPassthrough = true
	req.VisionImages = images
	req.Messages = cleaned
	provider.Trace(r.Context(), "client.vision_passthrough", map[string]interface{}{
		"images": len(images), "stream": req.Stream, "model": req.Model,
	})
	return true
}
