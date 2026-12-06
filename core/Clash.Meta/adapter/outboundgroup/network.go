package outboundgroup

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/mihomo/component/nettype"
	C "github.com/metacubex/mihomo/constant"
	P "github.com/metacubex/mihomo/constant/provider"
	"github.com/metacubex/mihomo/log"
)

const (
	defaultNetworkDetectInterval = 5 * time.Second
	// A dial asks "is the network still the same?" at most this often, so that
	// leaving Wi-Fi is noticed on the next connection instead of the next tick.
	defaultNetworkDialThrottle = time.Second
	// Detection runs off the dial path, but the first answer has to exist before
	// the first connection, so it is waited for — briefly.
	networkFirstDetectTimeout = 2 * time.Second
	// A stuck interface dump must not wedge the watcher forever.
	networkDetectStale = 30 * time.Second
	// A switch is an event now, so the wait that closes the gap between "the
	// route changed" and "this dial" can be short: the detection behind it is a
	// few interface reads, not a network round trip.
	networkSyncTimeout     = 300 * time.Millisecond
	networkJSONSyncTimeout = 200 * time.Millisecond
	networkDefaultKey      = "default"
	// A cellular answer without a carrier says nothing about which carrier is in
	// use, so the group keeps what it had instead of guessing. The hold is capped:
	// a ROM that never reports MCC+MNC must not pin the wrong route forever.
	networkStickyMax = 5 * time.Minute
	// Unknown is not a network, it is a failed probe: Wi-Fi tearing down and
	// cellular not yet handed the default route leave a window where no table has
	// a usable route. Re-probe inside that window instead of acting on it.
	networkUnknownRetryInterval = 200 * time.Millisecond
	networkUnknownRetryBudget   = 5 * time.Second
	// How long the previous pick survives an unbroken run of Unknown answers.
	// Longer than the carrier hold because "no link at all" is usually a real
	// outage rather than a reporting gap, and the honest member for that is the
	// fallback one — but only after the link has had time to come back.
	networkUnknownStickyMax = 60 * time.Second
)

// NetworkOption is the `network` block of a network-aware group.
//
//	proxy-groups:
//	  - name: AUTO
//	    type: network
//	    network:
//	      wifi: [HK-01, JP-01]
//	      cellular-unicom: [HK-02]
//	      telecom: [HK-03]
//	      default: [DIRECT]
//	    detect-interval: 5
type NetworkOption struct {
	Network        map[string][]string `group:"network,omitempty"`
	DetectInterval int                 `group:"detect-interval,omitempty"`
	DetectTimeout  int                 `group:"detect-timeout,omitempty"`
	DetectURL      string              `group:"detect-url,omitempty"`
	DefaultNetwork string              `group:"default-network,omitempty"`
}

// Network is a proxy group whose member is chosen by the network the device is
// currently on. It re-evaluates on a ticker and whenever a dial finds the answer
// older than a second, so switching from Wi-Fi to mobile data moves traffic to
// the configured proxies on its own.
//
// Detection never runs on the dial path or in an HTTP handler: both read the
// cached answer and kick a background refresh. A blocking interface dump would
// otherwise stall every connection and every /proxies request with it.
type Network struct {
	*GroupBase
	disableUDP bool
	testUrl    string

	rules      map[string][]string // canonical key -> proxy names, in config order
	defaultKey string
	probeURL   string
	probeTO    time.Duration
	interval   time.Duration
	throttle   time.Duration

	mu       sync.RWMutex
	selected string
	snapshot nettype.Snapshot
	lastAt   time.Time
	selGen   uint64    // nettype generation this selection was computed from
	stuckAt  time.Time // when the group started holding a member through an unknown carrier

	refreshMu    sync.Mutex
	refreshing   bool
	refreshStart time.Time

	stopOnce sync.Once
	stop     chan struct{}
}

// DialContext implements C.ProxyAdapter
func (n *Network) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	c, err := n.currentProxy(true).DialContext(ctx, metadata)
	if err == nil {
		c.AppendToChains(n)
	}
	return c, err
}

// ListenPacketContext implements C.ProxyAdapter
func (n *Network) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	pc, err := n.currentProxy(true).ListenPacketContext(ctx, metadata)
	if err == nil {
		pc.AppendToChains(n)
	}
	return pc, err
}

// SupportUDP implements C.ProxyAdapter
func (n *Network) SupportUDP() bool {
	if n.disableUDP {
		return false
	}
	return n.currentProxy(false).SupportUDP()
}

// IsL3Protocol implements C.ProxyAdapter
func (n *Network) IsL3Protocol(metadata *C.Metadata) bool {
	return n.currentProxy(false).IsL3Protocol(metadata)
}

// Unwrap implements C.ProxyAdapter
func (n *Network) Unwrap(metadata *C.Metadata, touch bool) C.Proxy {
	return n.currentProxy(touch)
}

// Now implements ProxyGroup
func (n *Network) Now() string {
	return n.currentProxy(false).Name()
}

// Providers implements ProxyGroup
func (n *Network) Providers() []P.ProxyProvider {
	return n.providers
}

// Proxies implements ProxyGroup
func (n *Network) Proxies() []C.Proxy {
	return n.GetProxies(false)
}

// MarshalJSON implements C.ProxyAdapter
func (n *Network) MarshalJSON() ([]byte, error) {
	n.syncIfStale(networkJSONSyncTimeout)
	n.maybeKick()

	all := []string{}
	for _, proxy := range n.GetProxies(false) {
		all = append(all, proxy.Name())
	}

	n.mu.RLock()
	selected, snapshot := n.selected, n.snapshot
	n.mu.RUnlock()

	rules := make(map[string][]string, len(n.rules))
	for key, names := range n.rules {
		rules[key] = names
	}

	// When testUrl is the default value, leave it out so the dashboard keeps its
	// own setting, same as Selector does.
	var url string
	if n.testUrl != C.DefaultTestURL {
		url = n.testUrl
	}

	return json.Marshal(map[string]any{
		"type":          n.Type().String(),
		"now":           selected,
		"all":           all,
		"testUrl":       url,
		"hidden":        n.Hidden(),
		"icon":          n.Icon(),
		"emptyFallback": n.EmptyFallback().Name(),
		"network":       snapshot,
		"rules":         rules,
	})
}

// Close implements C.ProxyAdapter
func (n *Network) Close() error {
	n.stopOnce.Do(func() {
		close(n.stop)
	})
	return n.GroupBase.Close()
}

func (n *Network) currentProxy(touch bool) C.Proxy {
	n.syncIfStale(networkSyncTimeout)
	n.maybeKick()

	proxies := n.GetProxies(touch)

	n.mu.RLock()
	selected := n.selected
	n.mu.RUnlock()

	for _, proxy := range proxies {
		if proxy.Name() == selected {
			return proxy
		}
	}

	// Nothing picked yet (first use), or the chosen member was dropped by a
	// provider update. Wait for one detection so the first connection is not
	// silently sent through the fallback.
	n.refreshBounded(networkFirstDetectTimeout)

	n.mu.RLock()
	selected = n.selected
	n.mu.RUnlock()

	for _, proxy := range proxies {
		if proxy.Name() == selected {
			return proxy
		}
	}
	if len(proxies) > 0 {
		return proxies[0]
	}
	return n.EmptyFallback()
}

// syncIfStale closes the gap between a network switch and the connection that
// follows it: when the route watcher (or an API override) moved the generation,
// this waits for one detection before the caller reads the selection, instead of
// handing the new connection to the previous network's node.
//
// The wait is bounded and only happens after an actual change, so the steady
// state pays nothing.
func (n *Network) syncIfStale(timeout time.Duration) {
	n.mu.RLock()
	stale := n.selGen != nettype.Generation()
	n.mu.RUnlock()

	if !stale {
		return
	}
	n.refreshBounded(timeout)
}

// maybeKick refreshes in the background when the cached answer is older than the
// dial throttle. It never blocks.
func (n *Network) maybeKick() {
	n.mu.RLock()
	last := n.lastAt
	n.mu.RUnlock()

	if !last.IsZero() && time.Since(last) < n.throttle {
		return
	}
	n.kick()
}

// kick starts a detection in the background unless one is already running. A
// detection that has been running longer than networkDetectStale is assumed to
// be stuck and is allowed to be replaced.
func (n *Network) kick() {
	now := time.Now()

	n.refreshMu.Lock()
	if n.refreshing && now.Sub(n.refreshStart) < networkDetectStale {
		n.refreshMu.Unlock()
		return
	}
	n.refreshing, n.refreshStart = true, now
	n.refreshMu.Unlock()

	go func() {
		defer func() {
			n.refreshMu.Lock()
			n.refreshing = false
			n.refreshMu.Unlock()
		}()
		n.refresh()
	}()
}

// refreshBounded waits for one detection, but not forever.
func (n *Network) refreshBounded(timeout time.Duration) {
	want := nettype.Generation()
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		// Idempotent: returns at once when a detection is already running. The
		// loop re-kicks once that one finishes without having caught up.
		n.kick()

		n.mu.RLock()
		done := !n.lastAt.IsZero() && n.selGen >= want
		n.mu.RUnlock()
		if done {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}

	log.Warnln("[Network] group [%s] detection did not finish within %s", n.Name(), timeout)
}

func (n *Network) refresh() {
	// Read the generation before detecting, never after: a switch that lands
	// mid-detection must leave the stored generation behind the live one, so the
	// next dial syncs again instead of trusting a stale answer.
	gen := nettype.Generation()
	snapshot := n.detect()

	n.mu.RLock()
	previous := n.selected
	previousSnapshot := n.snapshot
	stuckAt := n.stuckAt
	n.mu.RUnlock()

	// 蜂窝但不知道是哪家运营商：内核只能从网卡名看出 cellular，MCC+MNC 还没到
	// （刚注册、双卡、或 ROM 屏蔽）。这时按 carrier 分档的配置会误落到
	// cellular/default 档——在 CTWAP 下那一档就是 DIRECT，也就是整机没网。
	// 所以保持不变，继续走上一张网选中的那条路，等真正的运营商上报来打破它。
	//
	// unknown 走同一条路，但理由不同：它不是"识别不出运营商"，是"什么都没探测到"
	// ——wlan0 断开、ccmni2 还没接过默认路由的那几秒，detectByInterface 返回 false，
	// Keys() 给出空列表，pick() 只能落到 default 档。19:56:16 那次整机断网 2 分 22 秒
	// 就是这么来的（日志里 switched "电信出口" -> "DIRECT", network: unknown）。
	if !concrete(snapshot) && previous != "" {
		limit := networkStickyMax
		if snapshot.Kind == nettype.Unknown {
			limit = networkUnknownStickyMax
		}
		if stuckAt.IsZero() {
			stuckAt = time.Now()
		}
		if time.Since(stuckAt) < limit {
			n.mu.Lock()
			n.snapshot, n.lastAt, n.selGen, n.stuckAt = snapshot, time.Now(), gen, stuckAt
			n.mu.Unlock()
			if previousSnapshot.String() != snapshot.String() {
				log.Infoln("[Network] group [%s] keeps %q on %s, was %s",
					n.Name(), previous, snapshot.String(), previousSnapshot.String())
			}
			return
		}
		// 超时仍拿不到：按已知信息重选一次，别把一条路粘死。
		log.Warnln("[Network] group [%s] stuck on %s for %s, falling back to %s",
			n.Name(), snapshot.String(), limit, n.pick(snapshot))
	}

	name := n.pick(snapshot)

	n.mu.Lock()
	previous = n.selected
	n.selected, n.snapshot, n.lastAt, n.selGen, n.stuckAt = name, snapshot, time.Now(), gen, time.Time{}
	n.mu.Unlock()

	if previous != name {
		log.Infoln("[Network] group [%s] switched %q -> %q, network: %s", n.Name(), previous, name, snapshot.String())
	}
}

// concrete reports whether the snapshot names a real network the group can act on.
//
// Two answers fail that test, for different reasons:
//   - Unknown: the probe itself failed. The route table was mid-rebuild (Wi-Fi
//     gone, cellular not yet up), so there is nothing to act on — retrying is the
//     answer, not re-picking.
//   - cellular without a carrier: the link is known but the carrier is not, and
//     the core can never know it on its own; an interface called ccmni3 says
//     "cellular" and nothing more.
//
// Both would otherwise fall through to the `default` key, which on 电信 CTWAP is
// DIRECT — a dead link.
func concrete(s nettype.Snapshot) bool {
	if s.Kind == nettype.Unknown {
		return false
	}
	if s.Kind == nettype.Cellular && s.Carrier == "" {
		return false
	}
	return true
}

func (n *Network) detect() nettype.Snapshot {
	// Unknown means "the probe could not see any usable route", not "the device is
	// on an unnamed network". A 200 ms retry turns the route-table rebuild that
	// happens on a Wi-Fi to cellular handover into a blip instead of a switch to
	// the fallback member.
	deadline := time.Now().Add(networkUnknownRetryBudget)

	for {
		snapshot := n.detectOnce()
		if snapshot.Kind != nettype.Unknown {
			return snapshot
		}
		if time.Now().After(deadline) {
			return snapshot
		}
		time.Sleep(networkUnknownRetryInterval)
	}
}

func (n *Network) detectOnce() nettype.Snapshot {
	if n.probeURL != "" {
		if snapshot, ok := nettype.Probe(n.probeURL, n.probeTO); ok {
			return snapshot
		}
	}
	return nettype.Current()
}

// pick walks the keys from most to least specific and returns the first proxy
// name that exists in the group. A key whose proxies are all missing is skipped
// rather than fatal, so a stale subscription does not break the group.
func (n *Network) pick(snapshot nettype.Snapshot) string {
	proxies := n.GetProxies(false)
	byName := make(map[string]C.Proxy, len(proxies))
	for _, proxy := range proxies {
		byName[proxy.Name()] = proxy
	}

	findIn := func(key string) (string, bool) {
		for _, name := range n.rules[key] {
			if _, ok := byName[name]; ok {
				return name, true
			}
		}
		return "", false
	}

	for _, key := range snapshot.Keys() {
		if name, ok := findIn(key); ok {
			return name
		}
	}

	if n.defaultKey != "" {
		if name, ok := findIn(n.defaultKey); ok {
			return name
		}
		if _, ok := byName[n.defaultKey]; ok { // 也允许直接写节点名
			return n.defaultKey
		}
	}

	if name, ok := findIn(networkDefaultKey); ok {
		return name
	}

	if len(proxies) > 0 {
		return proxies[0].Name()
	}
	return n.EmptyFallback().Name()
}

func (n *Network) watch() {
	ticker := time.NewTicker(n.interval)
	defer ticker.Stop()

	for {
		select {
		case <-n.stop:
			return
		case <-ticker.C:
			n.kick()
		}
	}
}

// NewNetwork builds a network-aware group.
//
// detect-interval: 0 uses the 5s default, a negative value disables the ticker
// and leaves detection to dial time only.
func NewNetwork(option GroupCommonOption, networkOption NetworkOption, emptyFallback C.Proxy, providers []P.ProxyProvider) (*Network, error) {
	rules, err := normalizeNetworkRules(networkOption.Network)
	if err != nil {
		return nil, err
	}

	var interval time.Duration
	switch {
	case networkOption.DetectInterval < 0:
		interval = 0
	case networkOption.DetectInterval == 0:
		interval = defaultNetworkDetectInterval
	default:
		interval = time.Duration(networkOption.DetectInterval) * time.Second
		if interval < time.Second {
			interval = time.Second
		}
	}

	timeout := time.Duration(networkOption.DetectTimeout) * time.Second
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	n := &Network{
		GroupBase: NewGroupBase(GroupBaseOption{
			Name:           option.Name,
			Type:           C.NetworkGroup,
			Hidden:         option.Hidden,
			Icon:           option.Icon,
			Filter:         option.Filter,
			ExcludeFilter:  option.ExcludeFilter,
			ExcludeType:    option.ExcludeType,
			TestTimeout:    option.TestTimeout,
			MaxFailedTimes: option.MaxFailedTimes,
			EmptyFallback:  emptyFallback,
			Providers:      providers,
			UsePosition:    option.UsePosition,
		}),
		disableUDP: option.DisableUDP,
		testUrl:    option.URL,
		rules:      rules,
		defaultKey: strings.ToLower(strings.TrimSpace(networkOption.DefaultNetwork)),
		probeURL:   strings.TrimSpace(networkOption.DetectURL),
		probeTO:    timeout,
		interval:   interval,
		throttle:   defaultNetworkDialThrottle,
		stop:       make(chan struct{}),
	}

	// 订阅路由变化：切网是事件，不是等下一轮轮询
	nettype.StartWatcher()

	// 先算一次，免得第一条连接落到兜底节点
	n.refreshBounded(networkFirstDetectTimeout)

	if n.interval > 0 {
		go n.watch()
	}

	n.mu.RLock()
	initial := n.snapshot.String()
	n.mu.RUnlock()

	log.Infoln("[Network] group [%s] ready, network: %s, interval: %s", option.Name, initial, interval)
	return n, nil
}

// NetworkProxyNames returns every proxy named by a `network` block, in a stable
// order and without duplicates. ParseProxyGroup uses it to widen the group's own
// `proxies` list, because that list is what the group can actually route to.
func NetworkProxyNames(raw map[string][]string) []string {
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	seen := make(map[string]struct{}, len(raw))
	names := make([]string, 0, len(raw))
	for _, key := range keys {
		for _, name := range raw[key] {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	return names
}

func normalizeNetworkRules(raw map[string][]string) (map[string][]string, error) {
	// Map iteration order is random; sorting the keys keeps the member order of
	// the group stable, which the dashboard and the cache both rely on.
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	rules := make(map[string][]string, len(raw))
	for _, key := range keys {
		names := raw[key]
		if len(names) == 0 {
			continue
		}
		canonical := canonicalNetworkKey(key)
		if canonical == "" {
			continue
		}
		rules[canonical] = append(rules[canonical], names...)
	}

	if len(rules) == 0 {
		return nil, fmt.Errorf("%w: `network` needs at least one non-empty key", errFormat)
	}
	return rules, nil
}

func canonicalNetworkKey(key string) string {
	kind, carrier := nettype.ParseKey(key)
	switch {
	case kind != nettype.Unknown && carrier != "":
		return string(kind) + "-" + carrier
	case carrier != "":
		return carrier
	case kind != nettype.Unknown:
		return string(kind)
	}
	return strings.ToLower(strings.TrimSpace(key))
}
