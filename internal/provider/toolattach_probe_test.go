package provider

// toolResponses[].attachments 图片通道探针。
//
// 背景：2026-12-03 逆向 ai-chat bundle（ai-chat-906a450e，2026-11-10）发现，浏览器
// 截图工具 browserTakeScreenshot 的描述写明 "relays it to you as a vision attachment"，
// 其实现返回三元组 [summary, content, attachments]，第三个返回值在 TOOL_RESPONSE 出站时
// 以 toolResponses[].attachments 透传。这是唯一已知的「模型看图」协议位；8 月探针
// （imgprobe_test.go）只测了 USER_QUERY 侧的 input.attachments/images/files/
// selectedContext，全部被静默忽略，未覆盖此通道。
//
// 另发现 /attachments/presign 端点（AIChatAPI 模块导出常量 $t，请求头与 /chat 相同；
// 裸探测返回业务层 ForbiddenError "Access token missing"，说明网关路由存在），
// 属用户→模型的上传通道，schema 未知，本探针暂不覆盖。
//
// 实验设计（对照+变体各一轮，同一会话内）：
//   阶段1：发 USER_QUERY 要求调用 get_weather（用产线 buildBody 原样出站），
//          从流里解析上游签发的 toolCallId + toolCallGroupId（native group，
//          服务端跟踪 pending）。
//   阶段2a（对照）：TOOL_RESPONSE 续期，toolResponses[0] 不带 attachments，
//          文本说明"没有图片"。预期模型描述天气、看不到图。
//   阶段2b（变体）：新会话重复阶段1，TOOL_RESPONSE 续期时 toolResponses[0].content
//          里描述"我已截图"，attachments 带 32x32 左红右蓝 PNG（Anthropic image block
//          形状）。模型答出「左红右蓝」= 通道打通。
//
// 判定口径与 imgprobe 相同：命中/被拒（INPUT_VALIDATION_ERROR，字段被识别）/忽略
// （请求通过但模型看不到图）。对照组必须成功，否则结果不可归因。
//
// 会真实消耗额度、打到线上。默认跳过，PROBE_TOOL_ATTACH=1 才运行：
//
//	PROBE_TOOL_ATTACH=1 \
//	DATABASE_PATH=<产线 store.db> \
//	PROBE_TOOL_ATTACH_MODEL=claude-opus-4-8 \
//	go test ./internal/provider -run TestToolAttachmentsProbe -v -count=1 -timeout 20m
//
// 可选 PROBE_TOOL_ATTACH_PROXY=1 走 proxy_urls 出口（与线上一致）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"ps2api/internal/store"
)

// toolAttachFlow 是一次完整流程的结果。
type toolAttachFlow struct {
	toolCallID    string
	groupID       string
	conversation  string
	seedEvents    []string
	seedErr       string
	respStatus    int
	respBodyBytes int
	answer        string
	respErr       string
	respEvents    []string
}

// runToolAttachSeed 发 USER_QUERY，要求模型调用 get_weather，解析签发的 tool call。
// 复用产线 buildBody/buildHeaders/chatURL/applyCookies/Client，与 imgprobe 同一模式。
func runToolAttachSeed(t *testing.T, p *Provider, acc *store.Account, tokens *Tokens, postmanModel string) *toolAttachFlow {
	t.Helper()
	flow := &toolAttachFlow{}

	p.ResetConversation(acc.ID)
	ask, _ := json.Marshal("Please call the get_weather tool with {\"city\":\"Tokyo\"} right now. " +
		"Do not answer from your own knowledge; emit the tool call.")
	req := &ChatRequest{
		Model: postmanModel,
		Messages: []ChatMessage{{Role: "user", Content: ask}},
		Tools: []interface{}{
			map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "get_weather",
					"description": "Get the current weather for a city. Call this whenever the user asks about weather.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"city": map[string]interface{}{"type": "string", "description": "City name"},
						},
						"required": []interface{}{"city"},
					},
				},
			},
		},
	}
	body := p.buildBody(req, tokens, postmanModel, acc.ID)
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal seed body: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.chatURL(tokens), bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("seed request: %v", err)
	}
	httpReq.Header = p.buildHeaders(tokens)
	client := p.Client
	egress := "direct"
	if c, e, viaProxy := p.proxies.selectFor(acc.ID, 0); viaProxy {
		client, egress = c, e
	}
	p.applyCookies(acc.ID, httpReq, egress)
	t.Logf("seed 出站 %dB → %s (出口=%s)", len(bodyBytes), httpReq.URL, egress)
	_ = egress

	resp, err := client.Do(httpReq)
	if err != nil {
		flow.seedErr = "transport: " + err.Error()
		return flow
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		flow.seedErr = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 600))
		return flow
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line == "data: [DONE]" {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var evt struct {
			EventType string          `json:"eventType"`
			Data      json.RawMessage `json:"data"`
		}
		if json.Unmarshal([]byte(payload), &evt) != nil {
			flow.seedEvents = append(flow.seedEvents, "RAW: "+truncate(line, 200))
			continue
		}
		switch evt.EventType {
		case "toolCallChunk":
			var d struct {
				Data struct {
					ToolCalls []struct {
						ID       string `json:"id"`
						GroupID  string `json:"toolCallGroupId"`
						MetaData struct {
							ConversationID string `json:"conversationId"`
						} `json:"metadata"`
					} `json:"toolCalls"`
					MetaData struct {
						ConversationID string `json:"conversationId"`
					} `json:"metadata"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(payload), &d) == nil {
				if d.Data.MetaData.ConversationID != "" {
					flow.conversation = d.Data.MetaData.ConversationID
				}
				for _, tc := range d.Data.ToolCalls {
					if tc.ID != "" {
						flow.toolCallID = tc.ID
						flow.groupID = tc.GroupID
					}
					if tc.MetaData.ConversationID != "" {
						flow.conversation = tc.MetaData.ConversationID
					}
				}
			}
			flow.seedEvents = append(flow.seedEvents, "toolCallChunk: "+truncate(payload, 300))
		case "conversation":
			var d struct {
				Data struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(payload), &d) == nil && d.Data.ID != "" {
				flow.conversation = d.Data.ID
			}
			flow.seedEvents = append(flow.seedEvents, "conversation: "+truncate(payload, 200))
		case "failure", "error":
			flow.seedErr = truncate(payload, 600)
			flow.seedEvents = append(flow.seedEvents, evt.EventType+": "+flow.seedErr)
		default:
			flow.seedEvents = append(flow.seedEvents, evt.EventType+": "+truncate(string(evt.Data), 120))
		}
	}
	if err := scanner.Err(); err != nil {
		flow.seedErr = "scan: " + err.Error()
	}
	return flow
}

// runToolAttachResponse 发 TOOL_RESPONSE 续期轮。attachKey 非空时 toolResponses[0]
// 携带 attachments（2026-12-03 实测：{key} 形状被拒 "Attachment key does not belong"，
// {id} 形状过校验；形状由 PROBE_TOOL_ATTACH_SHAPE 控制）。
func runToolAttachResponse(t *testing.T, p *Provider, acc *store.Account, tokens *Tokens, postmanModel string, seed *toolAttachFlow, attachKey string, attachByteSize int, attachReadURL string) *toolAttachFlow {
	t.Helper()
	out := &toolAttachFlow{toolCallID: seed.toolCallID, groupID: seed.groupID, conversation: seed.conversation}

	if seed.toolCallID == "" || seed.groupID == "" || seed.conversation == "" {
		out.respErr = fmt.Sprintf("seed 不完整: toolCallId=%q groupId=%q conversation=%q seedErr=%s",
			seed.toolCallID, seed.groupID, seed.conversation, truncate(seed.seedErr, 200))
		return out
	}

	ask, _ := json.Marshal("I took a screenshot for you. Look at the attached image and answer with exactly two words: " +
		"the color of the left half, then the color of the right half.")
	req := &ChatRequest{
		Model:    postmanModel,
		Messages: []ChatMessage{{Role: "user", Content: ask}},
	}
	body := p.buildBody(req, tokens, postmanModel, acc.ID)
	input, _ := body["input"].(map[string]interface{})

	entry := map[string]interface{}{
		"toolCallId":          seed.toolCallID,
		"content":             `{"status":"SUCCESS","message":"Screenshot captured successfully, attached for your review."}`,
		"toolResponseSummary": "Tool result: SUCCESS, screenshot attached",
		"toolResponseStatus":  "SUCCESS",
	}
	if attachKey != "" {
		// 2026-12-03 探针：服务端校验报 "Attachment key does not belong to the requesting
		// user" → 字段名为 key。形状以 {key: artifacts-id} 为第一猜测；服务端校验失败时
		// 对照 ATTACH_SHAPES 表逐一换形。
		shape := os.Getenv("PROBE_TOOL_ATTACH_SHAPE")
		var att interface{}
		switch shape {
		case "id":
			att = map[string]interface{}{"id": attachKey}
		case "full":
			att = map[string]interface{}{"id": attachKey, "mimeType": "image/png", "byteSize": attachByteSize}
		case "url":
			att = map[string]interface{}{"id": attachKey, "url": attachReadURL}
		case "nested":
			att = map[string]interface{}{"key": map[string]interface{}{"id": attachKey}}
		case "str":
			att = attachKey
		default:
			att = map[string]interface{}{"key": attachKey}
		}
		entry["attachments"] = []interface{}{att}
		t.Logf("attachments 形状=%s: %v", shape, att)
	}
	input["chatType"] = "TOOL_RESPONSE"
	input["query"] = ""
	input["conversationId"] = seed.conversation
	input["toolCallGroupId"] = seed.groupID
	input["toolResponse"] = ""
	delete(input, "toolResponse")
	delete(input, "agent")
	input["toolResponses"] = []interface{}{entry}

	bodyBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal response body: %v", err)
	}
	out.respBodyBytes = len(bodyBytes)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.chatURL(tokens), bytes.NewReader(bodyBytes))
	if err != nil {
		out.respErr = err.Error()
		return out
	}
	httpReq.Header = p.buildHeaders(tokens)
	client := p.Client
	egress := "direct"
	if c, e, viaProxy := p.proxies.selectFor(acc.ID, 0); viaProxy {
		client, egress = c, e
	}
	p.applyCookies(acc.ID, httpReq, egress)
	t.Logf("response(attachKey=%q) 出站 %dB (出口=%s)", attachKey, len(bodyBytes), egress)

	resp, err := client.Do(httpReq)
	if err != nil {
		out.respErr = "transport: " + err.Error()
		return out
	}
	defer resp.Body.Close()
	out.respStatus = resp.StatusCode
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		out.respErr = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 800))
		return out
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var text strings.Builder
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line == "data: [DONE]" {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var evt struct {
			EventType string          `json:"eventType"`
			Data      json.RawMessage `json:"data"`
		}
		if json.Unmarshal([]byte(payload), &evt) != nil {
			out.respEvents = append(out.respEvents, "RAW: "+truncate(line, 200))
			continue
		}
		switch evt.EventType {
		case "textChunk":
			var d struct {
				TextContent string `json:"textContent"`
			}
			_ = json.Unmarshal(evt.Data, &d)
			text.WriteString(d.TextContent)
		case "failure", "error":
			out.respErr = truncate(payload, 600)
			out.respEvents = append(out.respEvents, evt.EventType+": "+out.respErr)
		default:
			out.respEvents = append(out.respEvents, evt.EventType+": "+truncate(string(evt.Data), 150))
		}
	}
	if err := scanner.Err(); err != nil {
		out.respErr = "scan: " + err.Error()
	}
	out.answer = text.String()
	return out
}

func TestToolAttachmentsProbe(t *testing.T) {
	if os.Getenv("PROBE_TOOL_ATTACH") != "1" {
		t.Skip("设置 PROBE_TOOL_ATTACH=1 运行该探针（会真实消耗额度并打到线上上游）")
	}

	dbPath := os.Getenv("DATABASE_PATH")
	if dbPath == "" {
		dbPath = "./data/gateway.db"
	}
	dbPath = resolveExistingDB(t, dbPath)

	model := os.Getenv("PROBE_TOOL_ATTACH_MODEL")
	if model == "" {
		model = "claude-opus-4-8"
	}
	postmanModel, ok := ResolvePostmanModel(model)
	if !ok {
		t.Fatalf("模型无法解析: %s", model)
	}

	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("打开 store 失败 (%s): %v", dbPath, err)
	}
	defer s.Close()
	accs, err := s.ActiveAccounts()
	if err != nil {
		t.Fatalf("读取活跃账号失败: %v", err)
	}
	if len(accs) == 0 {
		t.Fatal("没有活跃账号，无法发起真实请求")
	}
	acc := accs[0]

	p := New()
	if os.Getenv("PROBE_TOOL_ATTACH_PROXY") == "1" {
		p.SetProxyList(func() []string {
			raw, _ := s.GetSetting("proxy_urls")
			return []string{raw}
		})
		t.Log("出口：走 proxy_urls 设置的代理（与线上一致）")
	} else {
		t.Log("出口：本机直连")
	}
	tokens, err := p.GetTokens(acc)
	if err != nil {
		t.Fatalf("账号 %s 凭据无效: %v", acc.Email, err)
	}

	pngBytes := redBluePNG()
	imgB64 := base64.StdEncoding.EncodeToString(pngBytes)
	t.Logf("账号=%s 模型=%s(%s) 图片=32x32 左红右蓝 PNG %dB → base64 %d 字符",
		acc.Email, model, postmanModel, len(pngBytes), len(imgB64))

	// ── 阶段2a：对照组（无 attachments）──
	t.Log("──── 对照组：TOOL_RESPONSE 不带 attachments ────")
	seedC := runToolAttachSeed(t, p, acc, tokens, postmanModel)
	logSeed(t, seedC)
	respC := runToolAttachResponse(t, p, acc, tokens, postmanModel, seedC, "", 0, "")
	logResponse(t, respC)
	time.Sleep(2 * time.Second)

	// ── 阶段2b：变体（带 attachments key 引用）──
	// 先 presign 上传一张左红右蓝 PNG，拿 artifacts key。
	attachKey, attachByteSize, attachReadURL, err := presignAndUpload(t, tokens, pngBytes)
	if err != nil {
		t.Fatalf("presign 上传失败: %v", err)
	}
	t.Logf("attachments key = %s readUrl=%.60s...", attachKey, attachReadURL)
	t.Log("──── 变体：TOOL_RESPONSE 带 attachments（左红右蓝 PNG 引用）────")
	seedI := runToolAttachSeed(t, p, acc, tokens, postmanModel)
	logSeed(t, seedI)
	respI := runToolAttachResponse(t, p, acc, tokens, postmanModel, seedI, attachKey, attachByteSize, attachReadURL)
	logResponse(t, respI)

	// ── 判定 ──
	t.Log("================ toolResponses[].attachments 探针 汇总 ================")
	if respC.respStatus != 200 || respC.answer == "" {
		t.Fatalf("对照组未成功(status=%d, 回答=%q, err=%s)——流程本身有问题，变体结果不可归因",
			respC.respStatus, truncate(respC.answer, 120), truncate(respC.respErr, 300))
	}
	t.Logf("对照组回答: %q", truncate(respC.answer, 300))

	ans := strings.ToLower(respI.answer)
	sawRed := strings.Contains(ans, "red") || strings.Contains(ans, "红")
	sawBlue := strings.Contains(ans, "blue") || strings.Contains(ans, "蓝")
	switch {
	case respI.respErr != "" && strings.Contains(respI.respErr, "INPUT_VALIDATION_ERROR"):
		t.Logf("被拒：attachments 形状 %q 被服务端拒绝。错误：%s",
			os.Getenv("PROBE_TOOL_ATTACH_SHAPE"), truncate(respI.respErr, 500))
		t.Log("已实测形状结论：{key}/{key:{id}}/裸串 拒；{id} 过但模型不见图；" +
			"{id,mimeType,byteSize} 命中。换 PROBE_TOOL_ATTACH_SHAPE=full 复跑。")
	case sawRed && sawBlue:
		t.Log("命中：模型答出左红右蓝 —— toolResponses[].attachments 图片通道打通！")
		t.Log("产线闭环：入站图片 → presign 上传 → TOOL_RESPONSE 续期轮 " +
			"toolResponses[].attachments=[{id,mimeType,byteSize}] 透传。")
	case respI.respStatus == 200 && respI.answer != "":
		t.Logf("忽略：形状 %q 请求通过但模型回答 %q —— 未看到图",
			os.Getenv("PROBE_TOOL_ATTACH_SHAPE"), truncate(respI.answer, 200))
	default:
		t.Fatalf("变体未产生可判定结果: status=%d err=%s", respI.respStatus, truncate(respI.respErr, 300))
	}
}

// presignAndUpload 走 /attachments/presign 拿 S3 预签名 URL，PUT 上传图片，
// 返回 (artifacts key, byteSize, readUrl)。请求头与 /chat 一致
// （x-access-token + x-multi-login-token + agent-mode-service）。
func presignAndUpload(t *testing.T, tokens *Tokens, png []byte) (string, int, string, error) {
	t.Helper()
	presignReq, _ := json.Marshal(map[string]interface{}{
		"attachments": []interface{}{
			map[string]interface{}{
				"mimeType": "image/png",
				"byteSize": len(png),
				"fileName": fmt.Sprintf("probe-%d.png", time.Now().UnixNano()),
			},
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "https://gateway.postman.com/attachments/presign", bytes.NewReader(presignReq))
	if err != nil {
		return "", 0, "", err
	}
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("x-access-token", tokens.AccessToken)
	if tokens.MultiLoginToken != "" {
		h.Set("x-multi-login-token", tokens.MultiLoginToken)
	}
	h.Set("x-pstmn-req-service", "agent-mode-service")
	h.Set("x-app-version", DesktopAppVersion)
	req.Header = h
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode != 200 {
		return "", 0, "", fmt.Errorf("presign HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	var pre struct {
		Result      string `json:"result"`
		Attachments []struct {
			ID        string `json:"id"`
			ByteSize  int    `json:"byteSize"`
			UploadURL string `json:"uploadUrl"`
			ReadURL   string `json:"readUrl"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(raw, &pre); err != nil {
		return "", 0, "", fmt.Errorf("presign 响应解析失败: %w (%s)", err, truncate(string(raw), 200))
	}
	if pre.Result != "success" || len(pre.Attachments) == 0 || pre.Attachments[0].UploadURL == "" {
		return "", 0, "", fmt.Errorf("presign 未返回 uploadUrl: %s", truncate(string(raw), 300))
	}
	a := pre.Attachments[0]
	put, err := http.NewRequestWithContext(ctx, "PUT", a.UploadURL, bytes.NewReader(png))
	if err != nil {
		return "", 0, "", err
	}
	put.Header.Set("Content-Type", "image/png")
	putResp, err := http.DefaultClient.Do(put)
	if err != nil {
		return "", 0, "", err
	}
	defer putResp.Body.Close()
	if putResp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(putResp.Body, 1024))
		return "", 0, "", fmt.Errorf("S3 PUT HTTP %d: %s", putResp.StatusCode, truncate(string(body), 200))
	}
	t.Logf("上传成功: key=%s readUrl=%.80s...", a.ID, a.ReadURL)
	return a.ID, a.ByteSize, a.ReadURL, nil
}

func logSeed(t *testing.T, f *toolAttachFlow) {
	t.Helper()
	if f.seedErr != "" {
		t.Logf("seed 错误: %s", truncate(f.seedErr, 500))
	}
	for _, e := range f.seedEvents {
		t.Logf("seed 事件 %s", e)
	}
	t.Logf("seed 结果: toolCallId=%q groupId=%q conversation=%q", f.toolCallID, f.groupID, f.conversation)
}

func logResponse(t *testing.T, f *toolAttachFlow) {
	t.Helper()
	t.Logf("response status=%d 出站=%dB", f.respStatus, f.respBodyBytes)
	if f.respErr != "" {
		t.Logf("response 错误: %s", truncate(f.respErr, 700))
	}
	for _, e := range f.respEvents {
		t.Logf("response 事件 %s", e)
	}
	if f.answer != "" {
		t.Logf("模型回答: %q", truncate(f.answer, 400))
	}
}
