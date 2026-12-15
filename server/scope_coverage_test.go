package server

import (
	"net"
	"sort"
	"testing"
)

// 模板填写区的三种写法都要能拆成 /24 块，且**填写区之外**的示例地址不能被当成目标。
// 这条很关键：模板正文里还有 203.0.113.0/24 这种 RFC5737 示例，一旦被算进分母，
// 覆盖率永远到不了 100%，任务就再也收不了尾。
func TestScopeBlocksFromFillInZone(t *testing.T) {
	desc := "━━━━━━━━━━ 填写区（创建任务时替换）━━━━━━━━━━\n" +
		"210.209.128.0/18\n" +
		"210.209.192.0/20\n" +
		"━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n" +
		"以上方【目标范围】为准。示例：203.0.113.0/24 是文档保留地址。"

	blocks, total := scopeBlocks(desc)
	if want := 64 + 16; len(blocks) != want {
		t.Fatalf("/24 块数 = %d, want %d", len(blocks), want)
	}
	if want := 16384 + 4096; total != want {
		t.Fatalf("IP 总数 = %d, want %d", total, want)
	}
	if !sort.StringsAreSorted(blocks) {
		t.Fatal("块列表必须有序，measureScope 用二分查找")
	}
	for _, b := range blocks {
		if b == "203.0.113" {
			t.Fatal("填写区之外的示例地址被当成了目标")
		}
	}
	// 首末块抽查
	if blocks[0] != "210.209.128" {
		t.Fatalf("首块 = %q, want 210.209.128", blocks[0])
	}
	if blocks[len(blocks)-1] != "210.209.207" {
		t.Fatalf("末块 = %q, want 210.209.207", blocks[len(blocks)-1])
	}
}

// 起止范围与逗号清单两种写法。
func TestScopeBlocksRangeAndList(t *testing.T) {
	blocks, _ := scopeBlocks("45.12.0.0-45.12.1.255, 91.193.58.12")
	got := map[string]bool{}
	for _, b := range blocks {
		got[b] = true
	}
	for _, want := range []string{"45.12.0", "45.12.1", "91.193.58"} {
		if !got[want] {
			t.Fatalf("缺少块 %s（实际 %v）", want, blocks)
		}
	}
	if len(blocks) != 3 {
		t.Fatalf("块数 = %d, want 3: %v", len(blocks), blocks)
	}
}

// 没有填写区（自由文本任务）时按首行取，且必须能解析出段。
func TestScopeBlocksFallsBackToFirstLine(t *testing.T) {
	blocks, total := scopeBlocks("93.184.0.0/16\n后面随便写点什么")
	if len(blocks) != 256 {
		t.Fatalf("块数 = %d, want 256", len(blocks))
	}
	if total != 65536 {
		t.Fatalf("IP 总数 = %d, want 65536", total)
	}
}

// 完全没有目标的任务不设门槛：返回空，ScopeGate 会直接放行。
func TestScopeBlocksEmptyWhenNoTarget(t *testing.T) {
	if blocks, total := scopeBlocks("随便一句话，没有任何地址"); len(blocks) != 0 || total != 0 {
		t.Fatalf("blocks=%v total=%d, want 0/0", blocks, total)
	}
}

// block24Of 只处理 IPv4，IPv6 应返回空串而不是 panic。
func TestBlock24Of(t *testing.T) {
	cases := map[string]string{
		"210.209.193.34": "210.209.193",
		"1.2.3.4":        "1.2.3",
		"255.255.255.1":  "255.255.255",
	}
	for in, want := range cases {
		ip := net.ParseIP(in)
		if ip == nil {
			t.Fatalf("解析 %q 失败", in)
		}
		if got := block24Of(ip); got != want {
			t.Fatalf("block24Of(%s) = %q, want %q", in, got, want)
		}
	}
	if got := block24Of(net.ParseIP("2606:4700::1111")); got != "" {
		t.Fatalf("IPv6 应返回空串，得到 %q", got)
	}
}

// covered_blocks 的解析：CIDR、起止（含全角/短横线连接符）、裸 IP、/24 前缀写法。
func TestExpandCoveredBlockSpecs(t *testing.T) {
	got := expandCoveredBlockSpecs([]string{
		"147.157.0.0/24", "147.157.0.0-147.157.2.255", "10.0.0.5",
		"10.0.1", "192.168.0.0–192.168.0.255", "not-an-ip", "",
	})
	want := map[string]bool{
		"147.157.0": true, "147.157.1": true, "147.157.2": true,
		"10.0.0": true, "10.0.1": true, "192.168.0": true,
	}
	seen := map[string]bool{}
	for _, b := range got {
		seen[b] = true
	}
	for b := range want {
		if !seen[b] {
			t.Fatalf("缺少块 %s（实际 %v）", b, got)
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("块数 = %d, want %d: %v", len(seen), len(want), got)
	}
	// 宽于 /24 的 CIDR 也要展开到每个 /24
	wide := expandCoveredBlockSpecs([]string{"172.16.0.0/23"})
	if len(wide) != 2 {
		t.Fatalf("/23 展开 = %v, want 2 块", wide)
	}
}
