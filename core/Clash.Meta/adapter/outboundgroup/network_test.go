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

// 未知运营商时，按运营商分档的组必须原地不动。
// 背景：内核只能从网卡名（ccmni3）看出 cellular，MCC+MNC 由 App 上报；
// 上报没到的那一两秒如果按 cellular/default 档重选，配置里那一档是
// DIRECT，而电信 CTWAP 下直连不通 —— 表现就是「切到电信后整机没网」。
func TestCarrierUnknown(t *testing.T) {
	cases := []struct {
		name string
		in   nettype.Snapshot
		want bool
	}{
		{"cellular 无运营商", nettype.Snapshot{Kind: nettype.Cellular}, true},
		{"cellular 有运营商", nettype.Snapshot{Kind: nettype.Cellular, Carrier: "telecom"}, false},
		{"wifi", nettype.Snapshot{Kind: nettype.Wifi}, false},
		{"unknown", nettype.Snapshot{Kind: nettype.Unknown}, false},
	}

	for _, c := range cases {
		if got := carrierUnknown(c.in); got != c.want {
			t.Errorf("%s: carrierUnknown(%s) = %v, want %v", c.name, c.in.String(), got, c.want)
		}
	}
}

// stickyHold 复现 refresh() 的分支判断，不启动真实探测：
// 只有「蜂窝 + 运营商未知 + 已有选择 + 未超时」才保持不动。
func stickyHold(selected string, snapshot nettype.Snapshot, stuckAt, now time.Time) bool {
	if !carrierUnknown(snapshot) || selected == "" {
		return false
	}
	if stuckAt.IsZero() {
		return true
	}
	return now.Sub(stuckAt) < networkStickyMax
}

func TestStickyOnUnknownCarrier(t *testing.T) {
	now := time.Now()
	cellular := nettype.Snapshot{Kind: nettype.Cellular}
	telecom := nettype.Snapshot{Kind: nettype.Cellular, Carrier: "telecom"}

	if !stickyHold("电信出口", cellular, time.Time{}, now) {
		t.Error("第一次遇到未知运营商：应保持上一个选择")
	}
	if !stickyHold("电信出口", cellular, now.Add(-time.Minute), now) {
		t.Error("未知运营商持续 1 分钟：应还在保持窗口内")
	}
	if stickyHold("电信出口", cellular, now.Add(-networkStickyMax-time.Second), now) {
		t.Error("超过 networkStickyMax：应放弃保持，按已知信息重选")
	}
	if stickyHold("电信出口", telecom, time.Time{}, now) {
		t.Error("运营商已知：不应保持，必须按新运营商切")
	}
	if stickyHold("", cellular, time.Time{}, now) {
		t.Error("还没有选择：不能保持空选择，必须让 pick 给出一个")
	}
}
