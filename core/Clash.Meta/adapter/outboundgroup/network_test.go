package outboundgroup

import (
	"slices"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/nettype"
)

func TestCanonicalNetworkKey(t *testing.T) {
	tests := map[string]string{
		"wifi":            "wifi",
		"Wi-Fi":           "wifi",
		"无线":              "wifi",
		"cellular":        "cellular",
		"mobile":          "cellular",
		"cellular-unicom": "cellular-unicom",
		"cellular-联通":      "cellular-unicom",
		"电信":              "telecom",
		"unicom":          "unicom",
		"default":         "default",
	}

	for key, want := range tests {
		if got := canonicalNetworkKey(key); got != want {
			t.Errorf("canonicalNetworkKey(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestNormalizeNetworkRules(t *testing.T) {
	rules, err := normalizeNetworkRules(map[string][]string{
		"wifi":     {"HK-01"},
		"Wi-Fi":    {"HK-02"}, // 同一个键的两种写法会合并
		"telecom":  {"HK-03"},
		"cellular": {},        // 空列表直接忽略
	})
	if err != nil {
		t.Fatalf("normalizeNetworkRules: %v", err)
	}

	// 合并顺序按原始键排序（"Wi-Fi" < "wifi"），这样同一份配置每次跑出来的
	// 成员顺序都一样——YAML map 本身不保序，能保证的只有确定性。
	if got, want := rules["wifi"], []string{"HK-02", "HK-01"}; !slices.Equal(got, want) {
		t.Errorf("rules[wifi] = %v, want %v", got, want)
	}
	if _, ok := rules["cellular"]; ok {
		t.Error("empty key should have been dropped")
	}
}

func TestNormalizeNetworkRulesRejectsEmpty(t *testing.T) {
	if _, err := normalizeNetworkRules(map[string][]string{"wifi": {}}); err == nil {
		t.Error("normalizeNetworkRules accepted an all-empty mapping")
	}
	if _, err := normalizeNetworkRules(nil); err == nil {
		t.Error("normalizeNetworkRules accepted a nil mapping")
	}
}

func TestNetworkProxyNamesIsStableAndDeduplicated(t *testing.T) {
	raw := map[string][]string{
		"wifi":     {"B", "A"},
		"cellular": {"A", "C"},
	}

	// Map iteration is random, so run it enough times to catch a wobbly order.
	for i := 0; i < 32; i++ {
		got := NetworkProxyNames(raw)
		want := []string{"A", "C", "B"} // keys sorted: cellular, wifi
		if !slices.Equal(got, want) {
			t.Fatalf("NetworkProxyNames = %v, want %v", got, want)
		}
	}
}

// concrete 判定：只有拿到真实网络才允许重选成员。
// 背景：内核只能从网卡名（ccmni3）看出 cellular，MCC+MNC 由 App 上报；
// 而换网瞬间 wlan0 已断、ccmni2 还没接过默认路由时，探测会返回 Unknown。
// 两种答案都会让 pick() 落到 default 档，配置里那一档是 DIRECT，
// 电信 CTWAP 下直连不通 —— 表现就是「整机没网」。
func TestConcrete(t *testing.T) {
	cases := []struct {
		name string
		in   nettype.Snapshot
		want bool
	}{
		{"unknown 探测失败", nettype.Snapshot{Kind: nettype.Unknown}, false},
		{"cellular 无运营商", nettype.Snapshot{Kind: nettype.Cellular}, false},
		{"cellular 有运营商", nettype.Snapshot{Kind: nettype.Cellular, Carrier: "telecom"}, true},
		{"wifi", nettype.Snapshot{Kind: nettype.Wifi}, true},
		{"ethernet", nettype.Snapshot{Kind: nettype.Ethernet}, true},
	}

	for _, c := range cases {
		if got := concrete(c.in); got != c.want {
			t.Errorf("%s: concrete(%s) = %v, want %v", c.name, c.in.String(), got, c.want)
		}
	}
}

// stickyHold 复现 refresh() 的分支判断，不启动真实探测：
// 只有「答案不具体 + 已有选择 + 未超过该答案的保持上限」才原地不动。
func stickyHold(selected string, snapshot nettype.Snapshot, stuckAt, now time.Time) bool {
	if concrete(snapshot) || selected == "" {
		return false
	}
	limit := networkStickyMax
	if snapshot.Kind == nettype.Unknown {
		limit = networkUnknownStickyMax
	}
	if stuckAt.IsZero() {
		return true
	}
	return now.Sub(stuckAt) < limit
}

func TestStickyOnUnconcreteSnapshot(t *testing.T) {
	now := time.Now()
	cellular := nettype.Snapshot{Kind: nettype.Cellular}
	unknown := nettype.Snapshot{Kind: nettype.Unknown}
	telecom := nettype.Snapshot{Kind: nettype.Cellular, Carrier: "telecom"}

	if !stickyHold("电信出口", cellular, time.Time{}, now) {
		t.Error("第一次遇到未知运营商：应保持上一个选择")
	}
	if !stickyHold("电信出口", unknown, time.Time{}, now) {
		t.Error("unknown：应保持上一个选择，不能落 default 档")
	}
	if !stickyHold("电信出口", unknown, now.Add(-30*time.Second), now) {
		t.Error("unknown 持续 30 秒：还在 networkUnknownStickyMax 内")
	}
	if stickyHold("电信出口", unknown, now.Add(-networkUnknownStickyMax-time.Second), now) {
		t.Error("unknown 超过 networkUnknownStickyMax：应放行，按已知信息重选")
	}
	if !stickyHold("电信出口", cellular, now.Add(-time.Minute), now) {
		t.Error("未知运营商持续 1 分钟：还在 networkStickyMax 内")
	}
	if stickyHold("电信出口", cellular, now.Add(-networkStickyMax-time.Second), now) {
		t.Error("超过 networkStickyMax：应放弃保持")
	}
	if stickyHold("电信出口", telecom, time.Time{}, now) {
		t.Error("运营商已知：不应保持，必须按新运营商切")
	}
	if stickyHold("", unknown, time.Time{}, now) {
		t.Error("还没有选择：不能保持空选择，必须让 pick 给出一个")
	}
}

// unknown 的保持上限必须比运营商未知的上限短：接口级探测失败通常几秒恢复，
// 60 秒还不恢复说明真的没网了，这时落 default 才合理。
func TestUnknownStickyShorterThanCarrierSticky(t *testing.T) {
	if networkUnknownStickyMax >= networkStickyMax {
		t.Errorf("networkUnknownStickyMax(%s) 应小于 networkStickyMax(%s)",
			networkUnknownStickyMax, networkStickyMax)
	}
	if networkUnknownRetryBudget >= networkUnknownStickyMax {
		t.Errorf("重探预算(%s) 必须小于保持上限(%s)",
			networkUnknownRetryBudget, networkUnknownStickyMax)
	}
}
