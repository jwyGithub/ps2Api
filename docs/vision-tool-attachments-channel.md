# Postman 上游图片识别通道逆向与实测（2026-12-03）

结论：**上游 Postman `/chat` 存在完整的图片输入通道**，经 `/attachments/presign` 上传 +
`toolResponses[].attachments` 引用，已用左红右蓝 PNG 实测命中（模型答出「red blue」）。

## 背景

此前（2026-08-25 imgprobe）结论「上游无图片通道」只覆盖了 USER_QUERY 侧
（`input.attachments/images/files/selectedContext` 全被静默忽略、`input.query` 强校验 string）。
2026-12-03 逆向 ai-chat bundle（`ai-chat-906a450e`，2026-11-10 CDN）发现浏览器截图工具
`browserTakeScreenshot` 自述 "relays it to you as a vision attachment"，其实现返回三元组
`[summary, content, attachments]`，attachments 在 TOOL_RESPONSE 出站时透传 →
`toolResponses[].attachments` 是真实的图片协议位。

## 实测闭环（三步，全部 200）

```
1. POST https://gateway.postman.com/attachments/presign
   头: x-access-token + x-multi-login-token + x-pstmn-req-service: agent-mode-service
       + x-app-version（与 /chat 同一套）
   体: {"attachments":[{"mimeType":"image/png","byteSize":108,"fileName":"x.png"}]}
   → 200 {"result":"success","attachments":[
        {"id":"artifacts/<teamId>/<userId>/<uuid>.png",
         "mimeType":"image/png","byteSize":108,
         "uploadUrl":"https://us-prod-agent-mode-chat-artifacts.s3.us-east-1.amazonaws.com/...<presigned PUT>",
         "readUrl":"...<presigned GET, 7天有效期>"}]}

2. PUT <uploadUrl>  (Content-Type: image/png, body=原始字节)
   → 200，S3 落桶（readUrl 回读逐字节一致）

3. TOOL_RESPONSE 续期轮（conversationId + toolCallGroupId + toolResponses[0]）:
   toolResponses[0] = {toolCallId, content, toolResponseSummary, toolResponseStatus:"SUCCESS",
                       attachments:[{"id":"artifacts/...","mimeType":"image/png","byteSize":108}]}
   → 200，服务端拉图喂模型 → 模型答出左红右蓝 ✓
```

## attachments 形状二分（PROBE_TOOL_ATTACH_SHAPE）

| 形状 | 结果 |
|---|---|
| `{key: id}` / `{key:{id}}` / 裸字符串 | `INPUT_VALIDATION_ERROR: "toolResponses[0]: Attachment key does not belong to the requesting user"` |
| `{id}` | 过校验，模型看不到图（静默丢弃） |
| `{id, url}` | 同上 |
| **`{id, mimeType, byteSize}`** | **命中** ✓ |

归属校验按 `id`（presign 时已注册到该 user）；**渲染给模型要求 mimeType/byteSize 完整**。
key 必须属于请求账号（`artifacts/<teamId>/<userId>/` 前缀与 token 对应），跨号引用被拒。

## 产线实现（2026-12-03 完成，旧外接视觉桥已整体移除）

- `internal/provider/imagechat.go`：两阶段直通核心。阶段1 seed 轮（USER_QUERY + 内部
  `vision_attachment` 工具诱导签发 native tool call）→ 阶段2 TOOL_RESPONSE 续期轮带
  `toolResponses[].attachments=[{id,mimeType,byteSize}]`，模型带图作答流式吐回。
  会话指纹按剥图后的消息存储，后续无图轮次走正常 Chat/StreamChat 前缀匹配续聊。
- `internal/api/vision.go`：`prepareVisionRequest` HTTP 装配——检测图片块置
  `req.VisionPassthrough` flag + 预提取图片；三个协议端点（anthropic/openai/responses）
  各自接入，Responses 在 responsesToOpenAI 之前扫原始 input（input_image 转换即丢）。
  tool_result.content 里嵌的图片递归下探提取（截图作为工具结果回传是常见路径）。
- 旧桥（provider/vision.go MediaResolver 外呼第三方视觉模型、vision_* 设置、
  dashboard「图片识别」页）全部删除。
- E2E 验证（探针 DB 账号，2026-12-03）：非流式红蓝图 → "Red and blue."；
  流式绿黄图 → "Green and yellow."。流式路径 seed 轮的 toolCalls 需回调侧累积
  （streamInternal 不填 res.ToolCalls，与 Chat 同构）。

## 未覆盖 / 待办

- 用户→模型的 USER_QUERY 直附图仍不存在（8 月探针结论不变）；presign 上传的图必须挂在
  TOOL_RESPONSE 轮才能被模型看到，网关以内部工具调用桥接实现。
- 懒加载 chunk 362317（browserTakeScreenshot 实现）未抓到，其 attachments 构造应与上表
  `full` 形状一致；不必再抓。

## 复跑方式

```
PROBE_TOOL_ATTACH=1 \
DATABASE_PATH=<含活跃账号的 gateway.db> \
PROBE_TOOL_ATTACH_MODEL=claude-opus-4-8 \
[PROBE_TOOL_ATTACH_PROXY=1] \
[PROBE_TOOL_ATTACH_SHAPE=full] \
go test ./internal/provider -run TestToolAttachmentsProbe -v -count=1 -timeout 15m
```

探针实现：`internal/provider/toolattach_probe_test.go`（seed 轮注册 get_weather 工具拿
native group → presign 上传 → 对照/变体两轮 TOOL_RESPONSE）。
