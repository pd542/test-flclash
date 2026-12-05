package config

import "testing"

// decode 走真实的 UnmarshalRawConfig，测试数据和线上配置走同一条解码路径。
func decode(t *testing.T, raw string) ([]map[string]any, map[string]map[string]any) {
	t.Helper()
	rawCfg, err := UnmarshalRawConfig([]byte(raw))
	if err != nil {
		t.Fatalf("UnmarshalRawConfig: %v", err)
	}
	return rawCfg.ProxyGroup, rawCfg.ProxyProvider
}

func TestResolveGroupDialerProxies(t *testing.T) {
	groups, providers := decode(t, `
proxy-groups:
  - {name: HOP, type: select, proxies: [h1, h2]}
  - {name: AUTO, type: url-test, dialer-proxy: HOP, proxies: [a1, a2]}
  - {name: NESTED, type: select, dialer-proxy: HOP, proxies: [AUTO, n1]}
  - {name: PLAIN, type: select, proxies: [p1]}
`)

	got, err := resolveGroupDialerProxies(groups, providers)
	if err != nil {
		t.Fatalf("resolveGroupDialerProxies: %v", err)
	}

	for _, name := range []string{"a1", "a2", "n1"} {
		if got[name] != "HOP" {
			t.Errorf("proxy %s -> %q, want HOP", name, got[name])
		}
	}
	// HOP 自己没有 dialer-proxy，它的成员不该被改写
	for _, name := range []string{"h1", "h2"} {
		if _, exists := got[name]; exists {
			t.Errorf("HOP has no dialer-proxy, member %s must not be rewritten", name)
		}
	}
	if _, exists := got["p1"]; exists {
		t.Error("PLAIN has no dialer-proxy, its members must not be rewritten")
	}
	if _, exists := got["AUTO"]; exists {
		t.Error("a group name must not appear in the per-proxy result")
	}
}

func TestResolveGroupDialerProxiesNestedInheritance(t *testing.T) {
	groups, providers := decode(t, `
proxy-groups:
  - {name: OUTER, type: select, dialer-proxy: HOP, proxies: [INNER]}
  - {name: INNER, type: select, proxies: [i1, i2]}
  - {name: HOP, type: select, proxies: [h1]}
`)

	got, err := resolveGroupDialerProxies(groups, providers)
	if err != nil {
		t.Fatalf("resolveGroupDialerProxies: %v", err)
	}

	for _, name := range []string{"i1", "i2"} {
		if got[name] != "HOP" {
			t.Errorf("nested member %s -> %q, want HOP", name, got[name])
		}
	}
	if _, exists := got["h1"]; exists {
		t.Error("HOP's own member must not be rewritten")
	}
}

func TestResolveGroupDialerProxiesInnerWins(t *testing.T) {
	groups, providers := decode(t, `
proxy-groups:
  - {name: OUTER, type: select, dialer-proxy: HOP, proxies: [INNER]}
  - {name: INNER, type: select, dialer-proxy: OTHER, proxies: [i1]}
  - {name: HOP, type: select, proxies: [h1]}
  - {name: OTHER, type: select, proxies: [o1]}
`)

	got, err := resolveGroupDialerProxies(groups, providers)
	if err != nil {
		t.Fatalf("resolveGroupDialerProxies: %v", err)
	}

	if got["i1"] != "OTHER" {
		t.Errorf("inner group's own dialer-proxy must win, got %q", got["i1"])
	}
}

func TestResolveGroupDialerProxiesSkipsSelfReference(t *testing.T) {
	groups, providers := decode(t, `
proxy-groups:
  - {name: LOOP, type: select, dialer-proxy: LOOP, proxies: [x1]}
`)

	// 组把自己当上游：加载期就该失败，而不是留到运行时的 dialer loop
	if _, err := resolveGroupDialerProxies(groups, providers); err == nil {
		t.Error("a group pointing at itself must be rejected")
	}
}

func TestResolveGroupDialerProxiesProvider(t *testing.T) {
	groups, providers := decode(t, `
proxy-groups:
  - {name: AUTO, type: url-test, dialer-proxy: HOP, use: [sub]}
  - {name: HOP, type: select, proxies: [h1]}
proxy-providers:
  sub:
    type: http
    url: https://example.com/sub.yaml
`)

	if _, err := resolveGroupDialerProxies(groups, providers); err != nil {
		t.Fatalf("resolveGroupDialerProxies: %v", err)
	}

	if providers["sub"]["dialer-proxy"] != "HOP" {
		t.Errorf("provider dialer-proxy = %v, want HOP", providers["sub"]["dialer-proxy"])
	}
}

func TestResolveGroupDialerProxiesKeepsProviderOverride(t *testing.T) {
	groups, providers := decode(t, `
proxy-groups:
  - {name: AUTO, type: url-test, dialer-proxy: HOP, use: [sub]}
  - {name: HOP, type: select, proxies: [h1]}
proxy-providers:
  sub:
    type: http
    url: https://example.com/sub.yaml
    dialer-proxy: DIRECT
`)

	if _, err := resolveGroupDialerProxies(groups, providers); err != nil {
		t.Fatalf("resolveGroupDialerProxies: %v", err)
	}

	if providers["sub"]["dialer-proxy"] != "DIRECT" {
		t.Errorf("an explicit provider dialer-proxy must win, got %v", providers["sub"]["dialer-proxy"])
	}
}

func TestToStringSlice(t *testing.T) {
	cases := []struct {
		in   any
		want int
	}{
		{[]any{"a", "b"}, 2},
		{[]any{"a", 1, "b"}, 2}, // 非字符串被丢掉
		{"solo", 1},
		{"", 0},
		{nil, 0},
		{42, 0},
	}
	for _, c := range cases {
		if got := toStringSlice(c.in); len(got) != c.want {
			t.Errorf("toStringSlice(%v) = %v, want %d items", c.in, got, c.want)
		}
	}
}
