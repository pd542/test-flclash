package outboundgroup

import (
	"slices"
	"testing"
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
