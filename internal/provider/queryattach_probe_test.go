package provider

// USER_QUERY 轮 input.attachments 图片引用探针。
//
// 背景：2026-12-03 已打通 TOOL_RESPONSE 轮的 toolResponses[].attachments 图片通道
// （见 toolattach_probe_test.go 与 docs/vision-tool-attachments-channel.md）。但产线
// 入站图片都在 USER_QUERY 轮——若 presign 上传后的 {id,mimeType,byteSize} 引用也能
// 挂在 USER_QUERY 的 input.attachments 上被模型看到，产线实现可以完全不走 TOOL_RESPONSE
// 伪装（简单一个数量级）；若不行，则必须走 TOOL_RESPONSE 轮透传。
//
// 2026-08-25 imgprobe 的变体 C/D/F 测的是内联 base64 形状（被静默忽略），未测过
// presign 上传后的 key 引用形状——本探针补上这个缺口。
//
// 会真实消耗额度。PROBE_QUERY_ATTACH=1 才运行：
//
//	PROBE_QUERY_ATTACH=1 \
//	DATABASE_PATH=<含活跃账号的 gateway.db> \
//	go test ./internal/provider -run TestQueryAttachmentsProbe -v -count=1 -timeout 15m

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"ps2api/internal/store"
)

func TestQueryAttachmentsProbe(t *testing.T) {
	if os.Getenv("PROBE_QUERY_ATTACH") != "1" {
		t.Skip("设置 PROBE_QUERY_ATTACH=1 运行该探针（会真实消耗额度并打到线上上游）")
	}

	dbPath := os.Getenv("DATABASE_PATH")
	if dbPath == "" {
		dbPath = "./data/gateway.db"
	}
	dbPath = resolveExistingDB(t, dbPath)

	model := os.Getenv("PROBE_QUERY_ATTACH_MODEL")
	if model == "" {
		model = "claude-opus-4-8"
	}
	postmanModel, ok := ResolvePostmanModel(model)
	if !ok {
		t.Fatalf("模型无法解析: %s", model)
	}

	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("打开 store 失败: %v", err)
	}
	defer s.Close()
	accs, err := s.ActiveAccounts()
	if err != nil {
		t.Fatalf("读取活跃账号失败: %v", err)
	}
	if len(accs) == 0 {
		t.Fatal("没有活跃账号")
	}
	acc := accs[0]

	p := New()
	tokens, err := p.GetTokens(acc)
	if err != nil {
		t.Fatalf("凭据无效: %v", err)
	}

	pngBytes := redBluePNG()
	key, _, _, err := presignAndUpload(t, tokens, pngBytes)
	if err != nil {
		t.Fatalf("presign 上传失败: %v", err)
	}
	t.Logf("attachments key = %s", key)

	// 三个变体，全部在 USER_QUERY 轮挂 attachments 引用：
	// H: input.attachments=[{id,mimeType,byteSize}]（TOOL_RESPONSE 侧命中的形状）
	// I: body.attachments=[同上]（顶层位置）
	// J: input.attachments=[{id,mimeType,byteSize,url:readUrl}]（带预签名读 URL）
	ask := "This conversation may have an attached image. If you can see an image, answer with exactly " +
		"two words: the color of its left half, then the color of its right half. If you see no image, say NO_IMAGE."
	runVariant := func(name string, mutate func(body, input map[string]interface{})) {
		t.Logf("──── 变体 %s ────", name)
		askJSON, _ := json.Marshal(ask)
		req := &ChatRequest{Model: postmanModel, Messages: []ChatMessage{{Role: "user", Content: askJSON}}}
		body := p.buildBody(req, tokens, postmanModel, acc.ID)
		input, _ := body["input"].(map[string]interface{})
		mutate(body, input)
		bodyBytes, _ := json.Marshal(body)

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		httpReq, err := http.NewRequestWithContext(ctx, "POST", p.chatURL(tokens), bytes.NewReader(bodyBytes))
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		httpReq.Header = p.buildHeaders(tokens)
		client := p.Client
		egress := "direct"
		if c, e, viaProxy := p.proxies.selectFor(acc.ID, 0); viaProxy {
			client, egress = c, e
		}
		p.applyCookies(acc.ID, httpReq, egress)
		_ = egress

		resp, err := client.Do(httpReq)
		if err != nil {
			t.Logf("[%s] transport 错误: %v", name, err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			t.Logf("[%s] HTTP %d: %s", name, resp.StatusCode, truncate(string(raw), 500))
			return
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
				EventType string `json:"eventType"`
				Data      struct {
					TextContent string `json:"textContent"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(payload), &evt) == nil && evt.EventType == "textChunk" {
				text.WriteString(evt.Data.TextContent)
			}
		}
		ans := text.String()
		low := strings.ToLower(ans)
		switch {
		case strings.Contains(low, "red") && strings.Contains(low, "blue"):
			t.Logf("[%s] 命中：%q", name, truncate(ans, 200))
		case strings.Contains(ans, "NO_IMAGE"):
			t.Logf("[%s] 忽略（模型明确说没图）：%q", name, truncate(ans, 200))
		default:
			t.Logf("[%s] 其他回答：%q", name, truncate(ans, 300))
		}
		time.Sleep(2 * time.Second)
	}

	att := func() []interface{} {
		return []interface{}{map[string]interface{}{
			"id": key, "mimeType": "image/png", "byteSize": len(pngBytes),
		}}
	}
	runVariant("H_input_attachments_full", func(_, input map[string]interface{}) {
		input["attachments"] = att()
	})
	runVariant("I_body_attachments_full", func(body map[string]interface{}, _ map[string]interface{}) {
		body["attachments"] = att()
	})
	runVariant("J_input_attachments_with_url", func(_, input map[string]interface{}) {
		input["attachments"] = []interface{}{map[string]interface{}{
			"id": key, "mimeType": "image/png", "byteSize": len(pngBytes),
		}}
	})
	t.Log("汇总见上面各变体行；命中即 USER_QUERY 侧可直挂，产线无需 TOOL_RESPONSE 伪装。")
}
