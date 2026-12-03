package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ps2api/internal/provider"
	"ps2api/internal/router"
	"ps2api/internal/store"
)

// 图片入站行为（2026-12-03 产线改造后）：带图请求不再 400 拒绝/外接视觉模型，
// 而是走 presign + toolResponses[].attachments 两阶段直通（见 provider/imagechat.go）。
// 这些测试锁定新契约：
//   - 可读图片（base64/data URL）→ 不在 HTTP 层被拒，正常进入路由（无账号时为 529 上游侧错误）
//   - 不可读图片（坏 base64、不可达 URL）→ 400 invalid_request_error
//   - document/input_file 仍 400（上游无 document 通道，未实测）

// mediaTestMux 返回一个不需要真实上游的 Server——HTTP 层的图片检测发生在触达
// 真实账号池之前；直通请求在无可用账号时返回 529（"No active accounts"）。
func mediaTestMux(t *testing.T) *http.ServeMux {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mux := http.NewServeMux()
	(&Server{Store: db, Router: router.New(db)}).Register(mux)
	return mux
}

// assertImagePassthrough 断言带图请求未被 HTTP 层 400 拒绝（进入路由后因无账号得 529）。
func assertImagePassthrough(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code == 400 {
		t.Fatalf("可读图片被 400 拒绝，直通链路未生效: %s", response.Body.String())
	}
	// 无账号时各端点的上游侧错误状态不同（Anthropic 529 overloaded_error / OpenAI 503
	// service_unavailable），但都不是 400——图片已通过 HTTP 层进入路由。
	if response.Code != 529 && response.Code != 503 {
		t.Fatalf("status = %d, want 529/503（无可用账号的上游侧错误；说明图片已通过 HTTP 层）: %s",
			response.Code, response.Body.String())
	}
}

// assertMediaRejected 断言响应是「因不支持媒体输入而 400」，并且文案可指导调用方改请求。
func assertMediaRejected(t *testing.T, response *httptest.ResponseRecorder, wantKind string) {
	t.Helper()
	if response.Code != 400 {
		t.Fatalf("status = %d, want 400（重试永远不会成功，必须是 4xx 让 SDK 立即停止）: %s",
			response.Code, response.Body.String())
	}
	var body map[string]interface{}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	errObj, ok := body["error"].(map[string]interface{})
	if !ok {
		t.Fatalf("缺少 error 对象: %s", response.Body.String())
	}
	if errObj["type"] != "invalid_request_error" {
		t.Fatalf("error.type = %v, want invalid_request_error", errObj["type"])
	}
	message, _ := errObj["message"].(string)
	kindNamed := strings.Contains(message, wantKind) ||
		strings.Contains(message, "图片内容无法读取") || strings.Contains(message, "图片识别")
	if !kindNamed {
		t.Fatalf("消息未点明被拒的媒体类型 %q: %q", wantKind, message)
	}
}

// Anthropic 协议：base64 image 块 → 直通。
func TestAnthropicImagePassthrough(t *testing.T) {
	response := post(mediaTestMux(t), "/v1/messages", `{
		"model":"claude-sonnet-4-6","max_tokens":128,
		"messages":[{"role":"user","content":[
			{"type":"text","text":"what is this"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}}
		]}]}`)

	assertImagePassthrough(t, response)
}

// Anthropic 协议：坏 base64 → 400（HTTP 层即可判定，重试无意义）。
func TestAnthropicImageUnreadableRejected(t *testing.T) {
	response := post(mediaTestMux(t), "/v1/messages", `{
		"model":"claude-sonnet-4-6","max_tokens":128,
		"messages":[{"role":"user","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!!!not-base64!!!"}}
		]}]}`)

	assertMediaRejected(t, response, "image")
	var body map[string]interface{}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["type"] != "error" {
		t.Fatalf("Anthropic 错误体缺少顶层 type:error: %s", response.Body.String())
	}
}

// Anthropic 协议：document(PDF) 块仍 400——上游无 document 通道。
func TestAnthropicDocumentInputRejected(t *testing.T) {
	response := post(mediaTestMux(t), "/v1/messages", `{
		"model":"claude-sonnet-4-6","max_tokens":128,
		"messages":[{"role":"user","content":[
			{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}
		]}]}`)

	assertMediaRejected(t, response, "document")
}

// OpenAI 协议：image_url data URL → 直通。
func TestOpenAIImagePassthrough(t *testing.T) {
	response := post(mediaTestMux(t), "/v1/chat/completions", `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":[
			{"type":"text","text":"what is this"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}}
		]}]}`)

	assertImagePassthrough(t, response)
}

// OpenAI 协议：不可达 http URL → 400。
func TestOpenAIImageUnreachableRejected(t *testing.T) {
	response := post(mediaTestMux(t), "/v1/chat/completions", `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":[
			{"type":"image_url","image_url":{"url":"http://127.0.0.1:1/nope.png"}}
		]}]}`)

	assertMediaRejected(t, response, "image")
}

// Responses 协议：input_image → 直通。这条最容易漏——responsesToOpenAI 会把 content
// 抽成纯文本，图片块在转换那一步就丢了，所以提取必须发生在转换之前、扫原始 input。
func TestResponsesImagePassthrough(t *testing.T) {
	response := post(mediaTestMux(t), "/v1/responses", `{
		"model":"claude-sonnet-4-6",
		"input":[{"type":"message","role":"user","content":[
			{"type":"input_text","text":"what is this"},
			{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}
		]}]}`)

	assertImagePassthrough(t, response)
}

// 图片可能藏在 tool_result 的 content 里（客户端把截图作为工具结果回传）。
// 提取必须递归下探 tool_result，否则这条路径的图片会被静默丢成占位符。
func TestNestedToolResultImageExtracted(t *testing.T) {
	response := post(mediaTestMux(t), "/v1/messages", `{
		"model":"claude-sonnet-4-6","max_tokens":128,
		"messages":[
			{"role":"user","content":"take a screenshot"},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"screenshot","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}}
			]}]}
		]}`)

	assertImagePassthrough(t, response)
}

// 不误伤：纯文本请求必须照常走到上游（这里没有可用账号，因此预期是上游侧错误而非 400）。
func TestPlainTextNotRejectedAsMedia(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/v1/messages", `{"model":"claude-sonnet-4-6","max_tokens":128,"messages":[{"role":"user","content":"hello"}]}`},
		{"/v1/messages", `{"model":"claude-sonnet-4-6","max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`},
		{"/v1/chat/completions", `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`},
		{"/v1/responses", `{"model":"claude-sonnet-4-6","input":"hello"}`},
	} {
		response := post(mediaTestMux(t), tc.path, tc.body)
		if response.Code == 400 {
			t.Errorf("%s 纯文本被误判为媒体输入: %s", tc.path, response.Body.String())
		}
	}
}

// text 块字符串值里出现 "type":"image" 这样的字面量不应触发任何媒体处理——JSON 里它是字符串。
func TestMediaLookalikeInTextNotRejected(t *testing.T) {
	body, err := json.Marshal(map[string]interface{}{
		"model": "claude-sonnet-4-6", "max_tokens": 128,
		"messages": []interface{}{map[string]interface{}{
			"role": "user",
			"content": []interface{}{map[string]interface{}{
				"type": "text",
				"text": `how do I send {"type":"image","source":{"type":"base64"}} to the API?`,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	response := post(mediaTestMux(t), "/v1/messages", string(body))
	if response.Code == 400 {
		t.Fatalf("提到 image 的纯文本被误拦: %s", response.Body.String())
	}
}

// 直接测 provider 层的图片提取（ExtractVisionImages）与媒体判定（UnsupportedMediaContent）。
func TestUnsupportedMediaKindMapping(t *testing.T) {
	cases := []struct {
		block string
		want  string
	}{
		{`{"type":"image","source":{}}`, "image"},
		{`{"type":"image_url","image_url":{}}`, "image"},
		{`{"type":"input_image","image_url":"x"}`, "image"},
		{`{"type":"document","source":{}}`, "document"},
		{`{"type":"file","file":{}}`, "document"},
		{`{"type":"input_file","file_id":"x"}`, "document"},
	}
	for _, tc := range cases {
		content := json.RawMessage(`[` + tc.block + `]`)
		kind, ok := provider.UnsupportedMediaContent([]provider.ChatMessage{{Role: "user", Content: content}})
		if !ok || kind != tc.want {
			t.Errorf("%s → (%q, %v), want (%q, true)", tc.block, kind, ok, tc.want)
		}
	}
	// 文本与工具块不该被判为媒体。
	for _, block := range []string{
		`{"type":"text","text":"hi"}`,
		`{"type":"tool_use","id":"t","name":"n","input":{}}`,
		`{"type":"tool_result","tool_use_id":"t","content":"ok"}`,
	} {
		content := json.RawMessage(`[` + block + `]`)
		if kind, ok := provider.UnsupportedMediaContent([]provider.ChatMessage{{Role: "user", Content: content}}); ok {
			t.Errorf("%s 被误判为媒体 %q", block, kind)
		}
	}
}

// ExtractVisionImages：base64 图被替换为占位文本块，字符串 content 原样保留。
func TestExtractVisionImagesReplacesBlocks(t *testing.T) {
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	msgs := []provider.ChatMessage{
		{Role: "system", Content: json.RawMessage(`"be brief"`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"what is this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}]`)},
	}
	images, cleaned, ok := provider.ExtractVisionImages(msgs)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if len(images) != 1 || images[0].MimeType != "image/png" || len(images[0].Data) == 0 {
		t.Fatalf("images = %+v, want 1 张可解码 PNG", images)
	}
	// 字符串 content 原样；blocks content 被替换成占位文本。
	var s string
	if err := json.Unmarshal(cleaned[0].Content, &s); err != nil || s != "be brief" {
		t.Fatalf("system 消息应原样保留: %s err=%v", cleaned[0].Content, err)
	}
	var blocks []map[string]interface{}
	if err := json.Unmarshal(cleaned[1].Content, &blocks); err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 || blocks[1]["text"] != "[image attached]" {
		t.Fatalf("图片块应替换为占位文本: %v", blocks)
	}
	// 原始入站消息不被改动。
	if !strings.Contains(string(msgs[1].Content), `"image"`) {
		t.Fatal("原始消息被修改了，ExtractVisionImages 必须返回副本")
	}
}
