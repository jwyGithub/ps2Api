package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ps2api/internal/store"
)

// ─── 系统设置（真实持久化到 SQLite settings 表）──────────────────

type settingDef struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Type        string   `json:"type"` // number | bool | text | select
	Default     string   `json:"default"`
	Description string   `json:"description"`
	Options     []string `json:"options,omitempty"` // select 类型的可选值
	// Group 标记该项所属的独立页面分组。为空时在「系统设置-网关配置」表单里渲染；
	// 值为 "proxy" 的项由独立的「代理出口」菜单页管理，不在通用设置表单中出现。
	Group string `json:"group,omitempty"`
}

// settingDefs 是面板可配置项的白名单。前端按此渲染表单，PUT 只接受这些键。
var settingDefs = []settingDef{
	{Key: "retry_count", Label: "请求重试次数", Type: "number", Default: "3", Description: "普通失败（超时/5xx/限流/额度耗尽等）单次请求最多重试几次（在号池内切换账号）。网关(Cloudflare 403)拦截不重试、不换号，直接返回"},
	{Key: "failover_enabled", Label: "失败自动切换账号", Type: "bool", Default: "true", Description: "关闭后单次请求失败不再换号重试"},
	{Key: "gateway_cooldown_seconds", Label: "网关拦截冷却(秒)", Type: "number", Default: "300", Description: "账号被上游 Cloudflare 风控拦截(403)后进入冷却，此时长内号池优先跳过该账号、改用健康账号；到期自动恢复"},
	{Key: "prefer_quota_on_403", Label: "403 换号选号策略", Type: "select", Default: "ratio", Options: []string{"ratio", "absolute", "off"}, Description: "遇网关(403)换号时如何挑下一个账号：ratio=剩余额度比例(RateRemaining/RateLimit)最高优先，各账号额度上限不一致时更公平(默认)；absolute=剩余额度绝对值最高优先；off=关闭额度优先，换号也走普通负载轮询"},
	{Key: "account_reservation_seconds", Label: "账号占用避让(秒)", Type: "number", Default: "90", Description: "一个客户端用过某账号后，此时长内普通轮询选号会优先避开它，把不同客户端摊到不同账号，避免多客户端挤同一号导致额度被快速烧穿、频繁换号。纯软避让：没有别的空闲号时仍会复用，不影响可用性；也不影响会话粘性(续聊照常回原号)。设为 0 关闭"},
	{Key: "log_retention", Label: "日志页展示条数", Type: "number", Default: "100", Description: "实时日志与部分聚合最多展示的最近日志条数"},
	{Key: "cache_probe_enabled", Label: "缓存探针（影子度量）", Type: "bool", Default: "false", Description: "只度量不改返回：记录可缓存请求指纹，用真实流量测潜在命中率。长期开启会让探针表增长，测完可关"},
	{Key: "cache_enabled", Label: "响应缓存", Type: "bool", Default: "false", Description: "开启后，单发无状态请求的「成功且无工具调用」响应在网关缓存 24h，相同请求直接回放、零上游调用（省额度）。命中时 usage 报告 cached_tokens"},
	{Key: "proxy_enabled", Label: "启用出口代理", Type: "bool", Default: "false", Group: "proxy", Description: "开启后所有发往上游的请求都经代理池出站（不再直连），遇 Cloudflare 403 重试时自动轮换出口 IP；仅对纯源 IP 限速有效"},
	{Key: "proxy_urls", Label: "代理出口列表", Type: "text", Default: "", Group: "proxy", Description: "换行或逗号分隔的代理 URL，支持 http/https/socks5，如 socks5://127.0.0.1:1080、http://user:pass@host:port。同一账号默认粘同一出口，403 才换下一个出口 IP 轮换"},
	{Key: "proxy_fallback_direct", Label: "代理全挂兜底直连", Type: "bool", Default: "false", Group: "proxy", Description: "开启后，当出口代理不可达（拨号/CONNECT 失败）时改用本机直连重试一次而非直接失败；关闭则严格只走代理（代理全挂即请求失败）。默认关闭"},
	// 模型映射（modelmap）：客户端传来的模型名按此表改写后出站，未配置原样透传。
	// 值为 JSON 对象（前端「模型映射」页负责编辑），响应里的 model 字段仍回写客户端原名。
	{Key: "model_mapping", Label: "模型映射表", Type: "text", Default: "", Group: "modelmap", Description: "JSON 对象 {\"客户端模型\":\"实际发送模型\"}，未命中的模型原样透传"},
}

func defaultSettings() map[string]string {
	m := map[string]string{}
	for _, d := range settingDefs {
		m[d.Key] = d.Default
	}
	return m
}

// allSettings 返回默认值 + 数据库覆盖后的完整配置。
func (s *Server) allSettings() map[string]string {
	out := defaultSettings()
	rows, err := s.Store.ListSettings()
	if err != nil {
		return out
	}
	for k, v := range rows {
		if _, ok := out[k]; ok {
			out[k] = v
		}
	}
	return out
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	jsonWrite(w, 200, map[string]interface{}{
		"settings": s.allSettings(),
		"defs":     settingDefs,
	})
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var q struct {
		Settings map[string]string `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		jsonError(w, 400, err.Error(), "invalid_request")
		return
	}
	valid := map[string]bool{}
	for _, d := range settingDefs {
		valid[d.Key] = true
	}
	for k, v := range q.Settings {
		if !valid[k] {
			jsonError(w, 400, "unknown setting key: "+k, "invalid_request")
			return
		}
		// 代理出口列表、模型映射表允许被清空（删空分别回退直连/全部透传）；
		// 其它设置项保留「空值跳过」语义，避免误把未随表单提交的项清掉。
		if v == "" && k != "proxy_urls" && k != "model_mapping" {
			continue
		}
		if err := s.Store.SetSetting(k, v); err != nil {
			jsonError(w, 500, err.Error(), "internal_error")
			return
		}
	}
	jsonWrite(w, 200, map[string]interface{}{"success": true, "settings": s.allSettings()})
}

// proxyCheck 检测出口代理连通性与响应速度。
// 请求体可选传 {"urls":"..."}（换行/逗号分隔）临时检测未保存的配置；
// 未传则检测已保存的 proxy_urls。返回每个出口的 ok/latencyMs/error。
func (s *Server) proxyCheck(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var q struct {
		URLs string `json:"urls"`
	}
	_ = json.NewDecoder(r.Body).Decode(&q) // body 可选，忽略解析错误
	raw := strings.TrimSpace(q.URLs)
	if raw == "" {
		raw, _ = s.Store.GetSetting("proxy_urls")
		raw = strings.TrimSpace(raw)
	}
	if raw == "" {
		jsonError(w, 400, "未配置代理 URL，请先在代理出口列表中填写", "invalid_request")
		return
	}
	// 总超时兜住并发检测（单个代理 8s，此处给足余量应对多个出口）。
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	results := s.Router.Provider.CheckProxies(ctx, []string{raw})
	jsonWrite(w, 200, map[string]interface{}{"results": results})
}

// proxyTest 对单个代理做详细测试：连通上游 + 耗时，并额外经该代理查询出口公网 IP
// 与归属地（地区码/省/市/运营商）。请求体 {"url":"socks5://..."}。供代理页单条「测试」按钮调用。
func (s *Server) proxyTest(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var q struct {
		URL string `json:"url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&q)
	raw := strings.TrimSpace(q.URL)
	if raw == "" {
		jsonError(w, 400, "缺少代理 URL", "invalid_request")
		return
	}
	// 连通性 + 出口地理各 10s，留足余量。
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	result := s.Router.Provider.CheckProxyDetail(ctx, raw)
	jsonWrite(w, 200, map[string]interface{}{"result": result})
}

// ─── 统计分析聚合 ───────────────────────────────────────────────

func (s *Server) analytics(w http.ResponseWriter, r *http.Request) {
	days := 14
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 90 {
			days = n
		}
	}
	daily, err := s.Store.DailySeries(days)
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	hourly, err := s.Store.HourlySeries(24)
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	models, err := s.Store.ModelDistribution(days)
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	top, err := s.Store.AccountAggregates(days, 20)
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	channels, err := s.Store.ChannelComparison(days)
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	heatmap, err := s.Store.Heatmap(days)
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	today, err := s.Store.TodayCallsByAccount()
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	accounts, err := s.Store.ListAccounts()
	if err != nil {
		jsonError(w, 500, err.Error(), "internal_error")
		return
	}
	jsonWrite(w, 200, map[string]interface{}{
		"daily":         daily,
		"hourly":        hourly,
		"models":        models,
		"topAccounts":   top,
		"channels":      channels,
		"heatmap":       heatmap,
		"todayCalls":    today,
		"quotaForecast": buildQuotaForecast(accounts, time.Now()),
	})
}

// quotaForecast 按账号官方额度周期折算日均消耗，再推算到当前自然月月底。
type quotaForecast struct {
	Month               string  `json:"month"`
	DaysInMonth         int     `json:"daysInMonth"`
	DaysElapsed         int     `json:"daysElapsed"`
	DaysRemaining       int     `json:"daysRemaining"`
	ObservedAccounts    int     `json:"observedAccounts"`
	TotalAccounts       int     `json:"totalAccounts"`
	TotalLimit          float64 `json:"totalLimit"`
	TotalUsed           float64 `json:"totalUsed"`
	CurrentRemaining    float64 `json:"currentRemaining"`
	DailyConsumption    float64 `json:"dailyConsumption"`
	ForecastAdditional  float64 `json:"forecastAdditional"`
	ForecastMonthUsage  float64 `json:"forecastMonthUsage"`
	ForecastRemaining   float64 `json:"forecastRemaining"`
	Shortfall           float64 `json:"shortfall"`
	AverageAccountLimit float64 `json:"averageAccountLimit"`
	SuggestedAccounts   int     `json:"suggestedAccounts"`
	CoverageDays        float64 `json:"coverageDays"`
	NeedsRefill         bool    `json:"needsRefill"`
	Status              string  `json:"status"` // sufficient | refill | insufficient_data
}

func buildQuotaForecast(accounts []*store.Account, now time.Time) quotaForecast {
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	nextMonth := monthStart.AddDate(0, 1, 0)
	daysInMonth := nextMonth.Add(-time.Nanosecond).Day()
	daysElapsed := now.Day()
	daysRemaining := daysInMonth - daysElapsed
	if daysRemaining < 0 {
		daysRemaining = 0
	}

	f := quotaForecast{
		Month:         monthStart.Format("2006-01"),
		DaysInMonth:   daysInMonth,
		DaysElapsed:   daysElapsed,
		DaysRemaining: daysRemaining,
		TotalAccounts: len(accounts),
		Status:        "insufficient_data",
	}
	dailyConsumption := 0.0
	for _, account := range accounts {
		if account == nil || !account.Enabled || account.QuotaLimit <= 0 {
			continue
		}
		f.ObservedAccounts++
		f.TotalLimit += account.QuotaLimit
		f.CurrentRemaining += maxFloat(account.QuotaRemaining, 0)
		used := account.QuotaUsed
		// 兼容只有总量/剩余量的旧快照。
		if used <= 0 && account.QuotaLimit > account.QuotaRemaining {
			used = account.QuotaLimit - account.QuotaRemaining
		}
		if used > 0 {
			f.TotalUsed += used
			elapsed := daysElapsed
			if account.QuotaCycleStart != nil && account.QuotaCycleStart.Before(now) {
				cycleDays := int(math.Ceil(now.Sub(*account.QuotaCycleStart).Hours() / 24))
				if cycleDays > 0 {
					elapsed = cycleDays
				}
			}
			dailyConsumption += used / float64(maxInt(elapsed, 1))
		}
	}
	if f.ObservedAccounts == 0 {
		return f
	}
	f.DailyConsumption = dailyConsumption
	f.ForecastAdditional = f.DailyConsumption * float64(daysRemaining)
	f.ForecastMonthUsage = f.DailyConsumption * float64(daysInMonth)
	f.ForecastRemaining = f.CurrentRemaining - f.ForecastAdditional
	if f.ForecastRemaining < 0 {
		f.Shortfall = -f.ForecastRemaining
	}
	f.AverageAccountLimit = f.TotalLimit / float64(f.ObservedAccounts)
	if f.AverageAccountLimit > 0 && f.Shortfall > 0 {
		f.SuggestedAccounts = int(math.Ceil(f.Shortfall / f.AverageAccountLimit))
	}
	if f.DailyConsumption > 0 {
		f.CoverageDays = f.CurrentRemaining / f.DailyConsumption
	}
	f.NeedsRefill = f.Shortfall > 0
	if f.NeedsRefill {
		f.Status = "refill"
	} else {
		f.Status = "sufficient"
	}
	return f
}

func maxFloat(value, floor float64) float64 {
	if value < floor {
		return floor
	}
	return value
}

func maxInt(value, floor int) int {
	if value < floor {
		return floor
	}
	return value
}
