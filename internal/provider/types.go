package provider

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	// Desktop* 取自真实 macOS 桌面端「本地模式(localmode)」会话抓包(native/openai/openai.chls)——
	// 只有 localmode workspace 才暴露 executeShellCommand/readFile/listDirectory/searchInFiles
	// 这些本地工具。hash 是工具目录快照的指纹,随桌面构建版本漂移;换新版桌面端重新抓包对齐即可。
	DesktopAppVersion = "12.35.2-ui-261104-0231"
	// 2026-11-11 从 12.36.2 客户端 webview bundle（ai-chat-*.min.js，SW CacheStorage 提取，
	// 构建串 12.35.2-ui-261104-0231）逆向对齐。注意：装机 12.36.2 的云资产仍基于 12.35.2
	// UI build 生成 hash，版本串与 hash 必须同一套（错配是指纹破绽）：
	//   clienttools: clienttools-workspace_localmode_v12-desktop-<plat>-12.35.2-ui-261104-0231-94cfb9eae173
	//   kbterms:     kbterms-workspace_localmode_v12-desktop-<plat>-12.35.2-ui-261104-0231-640ccf1d524b
	// 平台形态同步切到 win32/Windows（与真实出站环境一致），见 buildHeaders。
	DesktopToolsHash   = "clienttools-workspace_localmode_v12-desktop-win32-12.35.2-ui-261104-0231-94cfb9eae173"
	DesktopKBTermsHash = "kbterms-workspace_localmode_v12-desktop-win32-12.35.2-ui-261104-0231-640ccf1d524b"
	DesktopChatURL     = "https://gateway.postman.com/chat"

	// Web* 取自真实浏览器 Web 会话抓包(native/claude/web-chat-1.txt，已知正常、未触发 403)。
	// product/toolsHash/termsHash 必须是同一个 workspace_v12 三元组，与真实浏览器逐字段一致——
	// 三者错配会导致服务端路由异常。换新版 Web 构建重新抓包对齐即可。
	WebAppVersion  = "12.24.0-260817-0232"
	WebToolsHash   = "clienttools-workspace_v12-browser-12.24.0-260817-0232-e18c30182b36"
	WebKBTermsHash = "kbterms-workspace_v12-browser-12.24.0-260817-0232-02e13a7c1aeb"
	WebProduct     = "workspace_v12"

	RequestTimeout = 300 * time.Second
	// MaxToolDescLen 限制 thirdParty 工具描述出站长度。codex 的 exec custom 工具描述约
	// 24KB，其中 512 字节之后才是关键语义(no console、text()/exit() 全局函数)——旧值 512
	// 恰好把它们截掉，模型写裸 JS 表达式得到空输出、误以为无权限而反复重试。放宽到 32KB
	// 全量放行；若上游对描述长度有 INPUT_VALIDATION_ERROR 硬限，再按实测收紧。
	MaxToolDescLen = 32 * 1024

	// MaxUpstreamQueryRunes 是上游 Postman 服务端对 input.query 的硬性校验上限。
	// 实测历史：2026-08-25 二分探测 10000 过/10001 即 INPUT_VALIDATION_ERROR；
	// 2026-11-27 短窗内曾消失（950k 直通）；2026-12-03 复测已恢复且与模型无关
	//（claude-sonnet-4-6 / claude-opus-4-8 / gpt-6.1-sol / gpt-6-sol 同边界）。
	// 该限制随上游部署状态波动，网关 cap 兜底必须常驻——上限消失时 cap 不生效
	//（无副作用），恢复时自动保护出站。
	MaxUpstreamQueryRunes = 10000

	// 折叠路径逐段预算（2026-09-10 事故契约，2026-12-03 随 cap 恢复重新启用）：
	// capUpstreamQuery 只做头 30%/尾 70% 的位置切分，巨型单段（42K system 等）
	// 会把后置渲染的原始任务推进中段省略区。折叠层先把各段压进预算，让
	// 任务块 + 待处理 tool-tail 恒落 cap 尾部保留区。

	// FoldedSystemBudgetRunes 限制折叠路径里单条 system 消息的渲染长度（保头保尾）。
	// skills 清单（foldedSystemParts 识别压缩）不占这个预算：清单是模型调用 skills
	// 的唯一依据，由 FoldedSkillListRunes 独立兜底。
	FoldedSystemBudgetRunes = 2000
	// FoldedSkillListRunes 是 skills 清单压缩后的独立预算：每条压成
	// "- name: 描述首句(≤80 rune)"，预算内装不下的尾部条目降级为「- name」。
	FoldedSkillListRunes = 4000
	// FoldedTextMsgBudgetRunes 限制折叠路径里单条历史 user/assistant 文本消息的渲染
	// 长度，也是「原始任务」后置渲染时的长度上限。
	FoldedTextMsgBudgetRunes = 2000
	// FoldedTailToolResultRunes 限制重放模式下待处理 tool-tail（query 本体）的长度：
	// 单条巨型工具结果若不截断会把 cap 尾部保留区整个吃掉，把后置渲染的任务再次
	// 挤进省略区。仅作用于重放折叠路径；命中已有会话时 tool-tail 仍不截断。
	FoldedTailToolResultRunes = 4000
)

// Tokens 兼容桌面（access_token）和 web（postman.sid）两种登录态。
type Tokens struct {
	AccessToken string `json:"access_token,omitempty"`
	// MultiLoginToken 仅桌面版使用：注册产线 PKCE consume 签发的 token 必须搭配
	// x-multi-login-token 头才能通过网关；真机桌面 App 的 token 留空即可（见 request.go）。
	MultiLoginToken    string `json:"multi_login_token,omitempty"`
	PostmanSID         string `json:"postman_sid,omitempty"`
	UserID             string `json:"user_id"`
	WorkspaceID        string `json:"workspace_id"`
	WorkspaceUUID      string `json:"workspace_uuid,omitempty"`
	WorkspaceSubdomain string `json:"workspace_subdomain,omitempty"`
	UserName           string `json:"user_name,omitempty"`
}

func (t *Tokens) IsWeb() bool     { return t.PostmanSID != "" && t.WorkspaceSubdomain != "" }
func (t *Tokens) IsDesktop() bool { return t.AccessToken != "" && !t.IsWeb() }

type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"` // string 或 content blocks 数组
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

type ChatRequest struct {
	Model             string        `json:"model"`
	Messages          []ChatMessage `json:"messages"`
	Stream            bool          `json:"stream,omitempty"`
	Tools             []interface{} `json:"tools,omitempty"`
	ToolChoice        interface{}   `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool         `json:"parallel_tool_calls,omitempty"`
	// Endpoint 调用来源兼容端点：anthropic(/v1/messages) | openai(/v1/chat/completions)，
	// 由 HTTP handler 注入，只进日志，不随请求体透传。
	Endpoint string `json:"-"`
	// ClientPath 是命中的入站路径原文(/v1/chat/completions | /v1/responses | /v1/messages)，
	// 由 HTTP handler 注入，只进请求日志。
	ClientPath string `json:"-"`
	// ClientBody 是客户端发来的原始请求体(JSON 原文)，由 HTTP handler 注入，只进请求日志。
	ClientBody string `json:"-"`
	// ClientHeaders 是客户端发来的入站请求头(JSON 原文)，由 HTTP handler 注入，只进请求日志。
	ClientHeaders string `json:"-"`
	// EgressAttempt 是本次出站的出口重试序号（由 router 每次重试递增）。0 用账号粘性出口，
	// 重试时 +1 切到下一个代理出口 IP；越过所有出口后回退本机直连。
	EgressAttempt int `json:"-"`
	// OutputConfig 是客户端发来的 output_config 字段(JSON 原文)，由 HTTP handler 注入，只进请求日志。
	OutputConfig map[string]interface{} `json:"output_config"`
	// WafProbe 标记本请求来自面板「WAF 检测」的在线探针：出站 query 跳过 WAF 中和。
	// 探针的存在意义是原样复现可疑内容验证是否触发 Cloudflare 拦截——中和会掐灭
	// 已知特征（叶子轮假阴性）。
	WafProbe bool `json:"-"`
	// Skills 是要注入出站体的技能清单（12.36.2 逆向，2026-11-11）。两个通道：
	//   - 顶层 availableSkills[]：{name,description,origin,source}，模型可见目录，
	//     服务端将其渲染进 query 的 [System skills] 段（透传无校验，见
	//     available-skills-experiment 结论）。
	//   - input.skills[]：{name,source,body?}，等价真实客户端「用户 @ 挂载技能」；
	//     source=postman 时 body 可省（服务端 fallback invokeSkill / discovery cache）。
	// 为空时两通道都发空数组，与真实客户端「无技能」形态一致。
	Skills []UpstreamSkill `json:"skills,omitempty"`
	// SkillsCatalogOnly 只发顶层目录（availableSkills），不发 input.skills ——
	// 对应「让模型知道技能存在但不预挂载正文」的用法；nil/空切片 = 无技能。
	// 仅当 len(Skills)>0 且此标志为 true 时生效。
	SkillsCatalogOnly bool `json:"skills_catalog_only,omitempty"`
	// ContextSeed 标记本请求是「上下文补种」轮：冷启动折叠时把 tail（最新消息渲染）
	// 替换为一段摘要指令，让上游模型复述任务状态后在服务端建立带完整历史的会话。
	// 由 streamInternal 的补种逻辑注入，客户端不可见（json:"-"）。
	ContextSeed bool `json:"-"`
	// VisionPassthrough 标记本请求带图片、走两阶段带图对话（presign 上传 +
	// TOOL_RESPONSE attachments 透传，见 imagechat.go）。由 HTTP 层检测到图片块时
	// 置位并剥图；provider invoke 分流到 VisionChat。客户端不可见（json:"-"）。
	VisionPassthrough bool `json:"-"`
	// VisionAttachmentsCache 是 HTTP 层预提取的图片（提取一次，避免重试时重复拉 URL）。
	// 仅在 VisionPassthrough=true 时非空，客户端不可见（json:"-"）。
	VisionImages []VisionImage `json:"-"`
}

// UpstreamSkill 是出站 skills 注入的单条技能（12.36.2 逆向形态）。
// 顶层目录条目 = Name+Description+Origin+Source；挂载条目 = Name+Source(+Body)。
type UpstreamSkill struct {
	// Name 是技能名（真实客户端里即 SKILL.md frontmatter 的 name）。
	Name string `json:"name"`
	// Description 是目录条目的描述（availableSkills 通道；挂载通道不带）。
	Description string `json:"description,omitempty"`
	// Origin 是技能来源目录标识：postman | postman|<dir>（如 .claude 目录扫出的条目）。
	// 空 postman 通道条目缺省为 "postman"。
	Origin string `json:"origin,omitempty"`
	// Source 枚举：postman（云端 postmanSkills）| repository（本地目录扫描）。
	Source string `json:"source,omitempty"`
	// Body 是 SKILL.md 正文（仅 input.skills 挂载通道；≤20000 字符时真实客户端才内联，
	// 网关侧放宽：有值就发，服务端接受；超长由调用方自行截断）。
	Body string `json:"body,omitempty"`
}

// ResultKind 是失败请求的首要分类（互斥）。KindNone 为零值表示「未分类」；
// 成功由 Result.Success 单独标记，不占用 Kind。原先散落在 Result 上的 6 个互斥
// 错误 bool（RateLimited/QuotaExhausted/AuthFailed/RequestRejected/UpstreamFailure/
// GatewayBlocked）统一收敛到此枚举，router 据此做单路分支决策。
type ResultKind int

const (
	// KindNone 未分类（默认零值）。
	KindNone ResultKind = iota
	// KindRateLimited 限频/上游波动：router 退避重试（排除该号换下一个）。
	KindRateLimited
	// KindQuotaExhausted 账号配额耗尽。
	KindQuotaExhausted
	// KindAuthFailed 会话失效属账号自身问题：标账号离线、换下一个号。
	KindAuthFailed
	// KindRequestRejected 失败源于请求内容本身(坏请求、工具名冲突等),而非账号健康。
	// 换账号重试无用且会污染整个号池,router 应直接返回、不标记账号。
	KindRequestRejected
	// KindUpstreamFailure 失败发生在上游调模型那一段(Postman → Bedrock,如 Policy Error),
	// 既非请求内容问题也非账号故障。router 不把账号标记为 error(避免一次上游抖动踢出号),
	// 且续聊时钉住原账号重试而不换号。详见 provider.isUpstreamModelFailure。
	KindUpstreamFailure
	// KindGatewayBlocked 请求被上游网关(Cloudflare)安全/风控拦截(WAF、Bot 评分、速率限制、
	// Managed Challenge)。有状态、按评分/速率判定的瞬时 403,router 应退避重试(不标记账号、不换号),
	// 而不是像 KindRequestRejected 那样直接返回。
	KindGatewayBlocked
)

// String 便于在 Trace/日志里读出分类名。
func (k ResultKind) String() string {
	switch k {
	case KindRateLimited:
		return "rate_limited"
	case KindQuotaExhausted:
		return "quota_exhausted"
	case KindAuthFailed:
		return "auth_failed"
	case KindRequestRejected:
		return "request_rejected"
	case KindUpstreamFailure:
		return "upstream_failure"
	case KindGatewayBlocked:
		return "gateway_blocked"
	default:
		return "none"
	}
}

// Diagnostics 汇集仅供排查/日志的字段，不参与重试或路由决策。
type Diagnostics struct {
	// RejectionDetail 是请求被网关拒绝时采集的排查上下文(如 Cloudflare Ray ID、
	// 出站 body 大小、响应体片段)。WAF 探测会抽取其中的 Ray ID 供证据表展示,
	// 方便定位 403 的具体诱因。
	RejectionDetail string
	// RequestBytes 是本次出站请求体(JSON marshal 后)的字节数。写入 request_logs 后
	// 用于按体积分桶统计 403 发生率,判断 body 大小与 Cloudflare 403 是否相关。
	RequestBytes int
	// UpstreamBody 是本次实际转发给上游 Postman 的请求体(JSON 原文)，供请求日志排查。
	UpstreamBody string
	// UpstreamHeaders 是本次实际发送给上游 Postman 的请求头(JSON 原文)，供请求日志排查。
	UpstreamHeaders string
	// UpstreamURL 是本次出站的上游 URL。
	UpstreamURL string
	// Egress 是本次出站选用的出口标识（代理标签或 direct）。
	Egress string
}

type Result struct {
	Success          bool
	Content          string
	ReasoningContent string
	ToolCalls        []ToolCall
	ActualModel      string
	ConversationID   string
	Usage            *Usage
	RateLimit        *RateLimit
	PromptTokens     int
	CompletionTokens int
	// Credits 是本次请求实际消耗的 AI credits：由上游 usage 的累计用量(usage.Usage) 相对
	// 账号请求前的快照(Account.QuotaUsed)的增量得到，取代 token 估算作为计量/计费口径。
	// PromptTokens/CompletionTokens 仅继续用于对外 OpenAI/Anthropic 响应的 usage 字段(客户端兼容)。
	Credits float64
	Error   string
	// Kind 是失败请求的首要分类（互斥）。成功时为 KindNone，由 Success 标记成功。
	Kind ResultKind
	// SessionCorrupt 表示本次失败意味着 Postman 服务端会话已损坏、不可再复用：要么上游把
	// TOOL_RESPONSE 消费后回了空流(没有 [DONE]/正文/工具/failure),要么再交同一组 tool call
	// 收到 TOOL_CALL_NOT_FOUND。provider 据此定点失效该会话映射(见 InvalidateConversation),
	// 使下一轮续聊因 LookupConversation 落空而降级为 conversationId=null 的 USER_QUERY 重建,
	// 不再反复把已消费的 toolCallId 交回死会话。它与 Kind 正交：随 KindRequestRejected
	// (TOOL_CALL_NOT_FOUND) 或 KindUpstreamFailure(空流) 一同置位。
	SessionCorrupt bool
	// Diag 汇集仅诊断/日志用的字段(Ray ID、出站体积、上游 body/头/URL、出口)，
	// 不参与重试或路由决策。
	Diag Diagnostics
	// Cached 表示本结果来自网关响应缓存回放（零上游调用）。HTTP 层据此在 usage 里
	// 报告 cached_tokens（OpenAI prompt_tokens_details / Anthropic cache_read_input_tokens）。
	Cached bool
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	GroupID  string `json:"-"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// EmitFunc 流式增量回调。
type EmitFunc func(d Delta) error

// normalizeThinkingLevel 归一出站 thinkingLevel。
// 合法值枚举来自 12.29.2 客户端 AI SDK 的 zod 契约（js/scratchpad/39.js）：
// effort: a.enum(["low","medium","high"]) —— 云端 agent 服务按此校验，
// 枚举外值属未定义行为（实测不报 400 但大概率被忽略），统一归一为 medium。
func normalizeThinkingLevel(v interface{}) string {
	switch s := strings.ToLower(strings.TrimSpace(fmt.Sprint(v))); s {
	case "low", "medium", "high":
		return s
	default:
		return "medium"
	}
}
