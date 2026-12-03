package provider

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// capUpstreamQuery 契约（2026-12-03 重建，上游 10000 rune 硬限已恢复）：
//   - ≤上限原样返回（含 WafProbe 路径的效果——不超限时字节零改动）
//   - 超限时保头 30% 保尾、中段省略，产物 rune 数 ≤ MaxUpstreamQueryRunes-100
//   - 头部保留 system/skills 段、尾部保留最新任务/工具结果
func TestCapUpstreamQueryUnderLimit(t *testing.T) {
	q := strings.Repeat("a", 5000)
	if got := capUpstreamQuery(q); got != q {
		t.Fatal("未超限的 query 被改动了")
	}
	// 恰好在边界（limit = 9900）
	q = strings.Repeat("a", MaxUpstreamQueryRunes-100)
	if got := capUpstreamQuery(q); got != q {
		t.Fatal("边界长度（=limit）的 query 被改动了")
	}
}

func TestCapUpstreamQueryOverLimit(t *testing.T) {
	// 43k query（Claude Code 真实形态：长 system + skills 目录 + 任务）
	q := strings.Repeat("[System] header. ", 100) + strings.Repeat("x", 41000) + "\n[User]\nlatest task: fix the bug"
	got := capUpstreamQuery(q)
	if n := utf8.RuneCountInString(got); n > MaxUpstreamQueryRunes-100 {
		t.Fatalf("cap 后 rune 数 %d 仍超上限 %d", n, MaxUpstreamQueryRunes-100)
	}
	if !strings.HasPrefix(got, "[System] header.") {
		t.Fatal("头部（system 段）未保留")
	}
	if !strings.HasSuffix(got, "latest task: fix the bug") {
		t.Fatal("尾部（最新任务）未保留")
	}
	if !strings.Contains(got, "[middle context omitted") {
		t.Fatal("中段省略标记缺失")
	}
	// 边界精确性：10001 rune 的 query（上游 10001 即拒）必须被 cap 进限内
	q = strings.Repeat("b", MaxUpstreamQueryRunes+1)
	if n := utf8.RuneCountInString(capUpstreamQuery(q)); n > MaxUpstreamQueryRunes-100 {
		t.Fatalf("10001 rune 形态 cap 失败: %d", n)
	}
}

// 多字节字符不被切碎：全中文 query cap 后仍是合法 UTF-8 且 rune 数达标。
func TestCapUpstreamQueryMultibyte(t *testing.T) {
	q := strings.Repeat("汉", MaxUpstreamQueryRunes*2)
	got := capUpstreamQuery(q)
	if !utf8.ValidString(got) {
		t.Fatal("cap 后 UTF-8 非法（多字节字符被切碎）")
	}
	if n := utf8.RuneCountInString(got); n > MaxUpstreamQueryRunes-100 {
		t.Fatalf("rune 数 %d 超上限", n)
	}
}
