package server

// landings_test.go —— 多落地的选路语义与白名单联动。
//
// 这些用例只依赖进程内缓存，不碰数据库也不碰网络，因此能精确表达"什么情况该
// 选哪条出口"这条规则本身。规则错了，线上表现为"流量悄悄走了兜底全局代理"，
// 从日志里几乎看不出来，所以必须有测试钉住。

import (
	"testing"

	pgdb "github.com/jishengkele/naxia/db"
)

// withLandingCache 临时替换进程内缓存，测试结束恢复。
func withLandingCache(t *testing.T, landings []*pgdb.Landing, routes []*pgdb.LandingRoute) {
	t.Helper()
	landingCacheMu.Lock()
	prev := landingCache
	landingCache = landingState{landings: landings, routes: routes}
	landingCacheMu.Unlock()
	t.Cleanup(func() {
		landingCacheMu.Lock()
		landingCache = prev
		landingCacheMu.Unlock()
	})
}

func mkLanding(id int64, name, proxy string, healthy, enabled bool) *pgdb.Landing {
	return &pgdb.Landing{
		ID: id, Name: name, ProxyURL: proxy,
		Healthy: healthy, Enabled: enabled,
		Purposes: []string{pgdb.PurposeGeneral},
	}
}

func mkRoute(purpose string, landingID int64, prio int) *pgdb.LandingRoute {
	return &pgdb.LandingRoute{Purpose: purpose, LandingID: landingID, Priority: prio, Enabled: true}
}

// 用途有专用绑定时，必须用专用落地，不能漏到 general。
func TestSelectLandingPrefersPurposeRoute(t *testing.T) {
	withLandingCache(t,
		[]*pgdb.Landing{
			mkLanding(1, "general", "socks5://g:1080", true, true),
			mkLanding(2, "scan", "socks5://s:1080", true, true),
		},
		[]*pgdb.LandingRoute{
			mkRoute(pgdb.PurposeGeneral, 1, 10),
			mkRoute(pgdb.PurposeScan, 2, 10),
		})

	if got := selectLanding(pgdb.PurposeScan); got == nil || got.ID != 2 {
		t.Fatalf("扫描用途应选中专用落地 2，得到 %+v", got)
	}
	if got := selectLanding(pgdb.PurposeGeneral); got == nil || got.ID != 1 {
		t.Fatalf("通用用途应选中落地 1，得到 %+v", got)
	}
}

// 该用途没有绑定 → 回落到 general，而不是直接判空。
func TestSelectLandingFallsBackToGeneral(t *testing.T) {
	withLandingCache(t,
		[]*pgdb.Landing{mkLanding(1, "general", "socks5://g:1080", true, true)},
		[]*pgdb.LandingRoute{mkRoute(pgdb.PurposeGeneral, 1, 10)})

	if got := selectLanding(pgdb.PurposeLLM); got == nil || got.ID != 1 {
		t.Fatalf("llm 用途无专用绑定时应回落到 general，得到 %+v", got)
	}
}

// 未探测（healthy=false）与停用的落地都不能被选中——这是"不要把流量送给一个
// 从没验证过的地址"的落点。
func TestSelectLandingSkipsUnhealthyAndDisabled(t *testing.T) {
	withLandingCache(t,
		[]*pgdb.Landing{
			mkLanding(1, "unprobed", "socks5://a:1080", false, true),
			mkLanding(2, "disabled", "socks5://b:1080", true, false),
			mkLanding(3, "ok", "socks5://c:1080", true, true),
		},
		[]*pgdb.LandingRoute{
			mkRoute(pgdb.PurposeGeneral, 1, 10),
			mkRoute(pgdb.PurposeGeneral, 2, 20),
			mkRoute(pgdb.PurposeGeneral, 3, 30),
		})

	if got := selectLanding(pgdb.PurposeGeneral); got == nil || got.ID != 3 {
		t.Fatalf("应跳过未探测与停用的落地，选中 3，得到 %+v", got)
	}
}

// 同用途多条落地时按 priority 升序；priority 相同按 id 升序（结果可复现）。
func TestSelectLandingOrdersByPriorityThenID(t *testing.T) {
	withLandingCache(t,
		[]*pgdb.Landing{
			mkLanding(5, "b", "socks5://b:1080", true, true),
			mkLanding(3, "a", "socks5://a:1080", true, true),
		},
		[]*pgdb.LandingRoute{
			mkRoute(pgdb.PurposeScan, 5, 20),
			mkRoute(pgdb.PurposeScan, 3, 20),
		})

	if got := selectLanding(pgdb.PurposeScan); got == nil || got.ID != 3 {
		t.Fatalf("同优先级应按 id 升序，选中 3，得到 %+v", got)
	}
}

// 没有任何落地时返回 nil，让调用方回退到 global_proxy——老部署升级后
// 行为必须与升级前完全一致。
func TestSelectLandingEmptyCacheAllowsGlobalProxyFallback(t *testing.T) {
	withLandingCache(t, nil, nil)
	if got := selectLanding(pgdb.PurposeGeneral); got != nil {
		t.Fatalf("无落地时应返回 nil 以便回退全局代理，得到 %+v", got)
	}
}

// 全部启用中的落地都要进白名单：故障转移发生在应用层，防火墙若只放当前那条，
// 切换瞬间的流量会被 REJECT。
func TestLandingAllowlistCoversEveryEnabledLanding(t *testing.T) {
	withLandingCache(t,
		[]*pgdb.Landing{
			mkLanding(1, "a", "http://127.0.0.1:1081", true, true),
			mkLanding(2, "b", "http://127.0.0.1:1082", true, true),
			mkLanding(3, "off", "http://127.0.0.1:1083", true, false),
		},
		nil)

	var got []string
	m := &Manager{}
	m.landingAllowlistRules(func(note, dest, proto, port string) {
		got = append(got, dest+":"+port)
	})

	want := map[string]bool{"127.0.0.1:1081": true, "127.0.0.1:1082": true}
	if len(got) != len(want) {
		t.Fatalf("白名单条数不对：%v", got)
	}
	for _, g := range got {
		if !want[g] {
			t.Fatalf("出现了不该放行的条目 %q（停用的落地不应进白名单）", g)
		}
	}
}
