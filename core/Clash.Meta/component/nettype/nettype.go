// Package nettype answers one question: which network is the device on right now?
//
// A network-aware proxy group needs that answer to pick its members, and there
// are three sources, in order of trust:
//
//  1. an explicit override pushed through the REST API (/network). This is how a
//     client that can actually see ConnectivityManager / TelephonyManager
//     reports "wifi" or "cellular-unicom". It wins until it expires.
//  2. a probe URL whose plain-text body names the network ("wifi",
//     "cellular-unicom", "telecom"). Useful when the carrier is only knowable
//     from the outside, e.g. by public IP.
//  3. the interface carrying the default route, classified by its name.
//
// The third source cannot tell China Unicom from China Telecom: nothing in an
// interface name says so. Carrier keys therefore only ever come from (1) or (2),
// and a config that keys on a carrier silently falls back to the plain kind when
// nobody reported one.
package nettype

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/metacubex/http"

	"github.com/metacubex/mihomo/log"
)

// Kind is the coarse category of the network in use.
type Kind string

const (
	Wifi     Kind = "wifi"
	Ethernet Kind = "ethernet"
	Cellular Kind = "cellular"
	Unknown  Kind = "unknown"
)

const (
	defaultCacheTTL    = 3 * time.Second
	defaultOverrideTTL = 30 * time.Minute
	defaultProbeTO     = 2 * time.Second

	// probeTarget is only used to ask the kernel which source address it would
	// pick; no packet is ever sent, because a UDP socket does not connect.
	probeTarget = "223.5.5.5:53"
)

// Snapshot is what a group matches against.
type Snapshot struct {
	Kind      Kind      `json:"kind"`
	Carrier   string    `json:"carrier,omitempty"`
	Interface string    `json:"interface,omitempty"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Keys returns every config key this snapshot should match, most specific
// first: "cellular-unicom", then "unicom", then "cellular".
func (s Snapshot) Keys() []string {
	keys := make([]string, 0, 3)
	if s.Kind != Unknown && s.Carrier != "" {
		keys = append(keys, string(s.Kind)+"-"+s.Carrier)
	}
	if s.Carrier != "" {
		keys = append(keys, s.Carrier)
	}
	if s.Kind != Unknown {
		keys = append(keys, string(s.Kind))
	}
	return keys
}

func (s Snapshot) String() string {
	switch {
	case s.Kind == Unknown && s.Carrier == "":
		return string(Unknown)
	case s.Carrier == "":
		return string(s.Kind)
	case s.Kind == Unknown:
		return s.Carrier
	default:
		return string(s.Kind) + "-" + s.Carrier
	}
}

var (
	mu       sync.RWMutex
	override *Snapshot
	expireAt time.Time
	cache    Snapshot
	cacheAt  time.Time

	// generation moves every time the answer does. A group compares the value it
	// last acted on against this one, which is how a switch becomes visible to
	// the very next dial instead of the next poll.
	generation atomic.Uint64
)

// Generation is a monotonic counter of "the answer changed". It is cheap enough
// to read on every dial.
func Generation() uint64 {
	return generation.Load()
}

// Refresh re-detects now and bumps the generation if the answer moved. It is
// called by the route watcher, so a Wi-Fi to cellular switch is an event rather
// than something to wait for.
func Refresh() Snapshot {
	// 有上报值时以它为准，探测没有意义
	if snapshot, ok := Override(); ok {
		return snapshot
	}

	snapshot := detect()

	mu.Lock()
	previous := cache
	changed := previous.Kind != snapshot.Kind || previous.Carrier != snapshot.Carrier
	cache, cacheAt = snapshot, time.Now()
	mu.Unlock()

	if changed {
		generation.Add(1)
		log.Infoln("[Network] detected %s -> %s (interface %s)", previous.String(), snapshot.String(), snapshot.Interface)
	}
	return snapshot
}

// Current returns the network in use, from the override if one is still valid,
// otherwise from the interface heuristic. Results are cached briefly because a
// group may ask on every dial.
func Current() Snapshot {
	now := time.Now()

	mu.RLock()
	if override != nil && now.Before(expireAt) {
		snapshot := *override
		mu.RUnlock()
		return snapshot
	}
	cached, at := cache, cacheAt
	mu.RUnlock()

	if !at.IsZero() && now.Sub(at) < defaultCacheTTL {
		return cached
	}

	snapshot := detect()

	mu.Lock()
	cache, cacheAt = snapshot, time.Now()
	mu.Unlock()

	return snapshot
}

// SetOverride records what a client says the network is. A zero ttl means the
// default (30 minutes); a negative ttl clears the override immediately.
func SetOverride(kind, carrier string, ttl time.Duration) error {
	if ttl < 0 {
		ClearOverride()
		return nil
	}

	k := normalizeKind(kind)
	c := normalizeCarrier(carrier)
	if k == Unknown && c == "" {
		return fmt.Errorf("unsupported network kind: %q", kind)
	}
	if k == Unknown { // a carrier is only ever reported on cellular
		k = Cellular
	}

	snapshot := Snapshot{Kind: k, Carrier: c, Source: "api", UpdatedAt: time.Now()}

	if ttl == 0 {
		ttl = defaultOverrideTTL
	}

	// A host that reports on every signal (Android does) repeats the same value;
	// only a real change may move the generation, or every report would drag the
	// group through a re-selection it does not need.
	changed := true

	mu.Lock()
	if override != nil && time.Now().Before(expireAt) &&
		override.Kind == snapshot.Kind && override.Carrier == snapshot.Carrier {
		changed = false
	}
	override = &snapshot
	expireAt = time.Now().Add(ttl)
	cache, cacheAt = Snapshot{}, time.Time{} // 覆盖值变了，缓存立刻失效
	mu.Unlock()

	if changed {
		generation.Add(1)
		log.Infoln("[Network] override set to %s for %s", snapshot.String(), ttl)
	} else {
		log.Debugln("[Network] override refreshed: %s for %s", snapshot.String(), ttl)
	}
	return nil
}

// ClearOverride drops the client-supplied value and falls back to detection.
func ClearOverride() {
	mu.Lock()
	had := override != nil
	override = nil
	expireAt = time.Time{}
	cache, cacheAt = Snapshot{}, time.Time{}
	mu.Unlock()

	if had {
		generation.Add(1)
		log.Infoln("[Network] override cleared, back to interface detection")
	}
}

// Override reports the current client-supplied value, if any.
func Override() (Snapshot, bool) {
	mu.RLock()
	defer mu.RUnlock()
	if override == nil || time.Now().After(expireAt) {
		return Snapshot{}, false
	}
	return *override, true
}

// Probe asks a URL what the network is. The body must be a key such as "wifi",
// "cellular", "cellular-unicom" or "telecom".
func Probe(url string, timeout time.Duration) (Snapshot, bool) {
	if url == "" {
		return Snapshot{}, false
	}
	if timeout <= 0 {
		timeout = defaultProbeTO
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Snapshot{}, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Snapshot{}, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return Snapshot{}, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return Snapshot{}, false
	}

	kind, carrier := ParseKey(string(body))
	if kind == Unknown && carrier == "" {
		return Snapshot{}, false
	}
	return Snapshot{Kind: kind, Carrier: carrier, Source: "probe", UpdatedAt: time.Now()}, true
}

// ParseKey splits a config key or probe body into a kind and a carrier. Either
// half may be empty: "wifi" -> (wifi, ""), "电信" -> (unknown, telecom),
// "cellular-unicom" -> (cellular, unicom).
func ParseKey(key string) (Kind, string) {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return Unknown, ""
	}

	// "cellular-unicom": split on the first dash, but only when the left half
	// really is a kind, so that "wi-fi" still parses as wifi.
	if idx := strings.IndexByte(k, '-'); idx > 0 {
		if kind := normalizeKind(k[:idx]); kind != Unknown {
			return kind, normalizeCarrier(k[idx+1:])
		}
	}

	if kind := normalizeKind(k); kind != Unknown {
		return kind, ""
	}
	return Unknown, normalizeCarrier(k)
}

func normalizeKind(s string) Kind {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "wifi", "wi-fi", "wlan", "wireless", "无线", "无线局域网":
		return Wifi
	case "cellular", "mobile", "lte", "4g", "5g", "wwan", "蜂窝", "移动网络":
		return Cellular
	case "ethernet", "wired", "lan", "有线", "以太网":
		return Ethernet
	}
	return Unknown
}

func normalizeCarrier(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "-":
		return ""
	case "unicom", "cu", "联通", "中国联通":
		return "unicom"
	case "telecom", "ct", "电信", "中国电信":
		return "telecom"
	case "cmcc", "mobile-cn", "chinamobile", "移动", "中国移动":
		return "cmcc"
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func detect() Snapshot {
	if snapshot, ok := detectByInterface(); ok {
		return snapshot
	}
	return Snapshot{Kind: Unknown, Source: "none", UpdatedAt: time.Now()}
}

func detectByInterface() (Snapshot, bool) {
	local, _ := outboundAddr()

	// 这里刻意用标准库的 net.Interfaces 而不是 component/iface：后者的缓存挂在
	// 一个全局 singledo 上，任何一处 netlink 转储卡住，所有调用方都会一起等。
	// 探测本身必须是无副作用的旁观者，不能借别人的锁。
	ifaces, err := net.Interfaces()
	if err != nil {
		return Snapshot{}, false
	}

	// 1) 默认路由出口所在的那块网卡，最诚实的答案
	if local.IsValid() {
		for i := range ifaces {
			it := &ifaces[i]
			if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
				continue
			}
			if !hasAddr(it, local) {
				continue
			}
			if kind := classify(it.Name); kind != Unknown {
				return Snapshot{Kind: kind, Interface: it.Name, Source: "iface", UpdatedAt: time.Now()}, true
			}
		}
	}

	// 2) 默认路由落在 tun 上（TUN 模式）：退化为给物理网卡打分
	bestName, bestKind, bestScore := "", Unknown, 0
	for i := range ifaces {
		it := &ifaces[i]
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
			continue
		}
		kind := classify(it.Name)
		if kind == Unknown {
			continue
		}
		// Wi-Fi wins over ethernet wins over cellular: a phone with both Wi-Fi
		// and mobile data up is normally using Wi-Fi.
		if score := scoreOf(kind); score > bestScore {
			bestName, bestKind, bestScore = it.Name, kind, score
		}
	}

	if bestName == "" {
		return Snapshot{}, false
	}
	return Snapshot{Kind: bestKind, Interface: bestName, Source: "iface", UpdatedAt: time.Now()}, true
}

func hasAddr(it *net.Interface, want netip.Addr) bool {
	addrs, err := it.Addrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		got, ok := netip.AddrFromSlice(ip)
		if ok && got.Unmap() == want {
			return true
		}
	}
	return false
}

func outboundAddr() (netip.Addr, error) {
	conn, err := net.Dial("udp4", probeTarget)
	if err != nil {
		return netip.Addr{}, err
	}
	defer conn.Close()

	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, fmt.Errorf("unexpected local address type %T", conn.LocalAddr())
	}
	addr, ok := netip.AddrFromSlice(udpAddr.IP)
	if !ok {
		return netip.Addr{}, fmt.Errorf("unexpected local address %v", udpAddr.IP)
	}
	return addr.Unmap(), nil
}

func scoreOf(kind Kind) int {
	switch kind {
	case Wifi:
		return 3
	case Ethernet:
		return 2
	case Cellular:
		return 1
	}
	return 0
}

func classify(name string) Kind {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return Unknown
	}

	// Tunnels and virtual devices. In TUN mode the default route lands on one of
	// these, and calling it "the current network" would be wrong.
	if hasAnyPrefix(n, "tun", "utun", "tap", "meta", "wg", "ppp", "ipsec", "docker", "veth", "br-", "virbr", "vmnet", "tailscale", "zt", "nordlynx") {
		return Unknown
	}

	// Cellular: Android rmnet/ccmni/pdp, iOS pdp_ip, Windows 蜂窝.
	if hasAnyPrefix(n, "rmnet", "ccmni", "pdp", "wwan", "seth", "cellular", "蜂窝") {
		return Cellular
	}

	if hasAnyPrefix(n, "wlan", "wl", "wifi", "wi-fi", "ap", "无线") {
		return Wifi
	}
	if runtime.GOOS == "darwin" && n == "en0" { // macOS: en0 is Wi-Fi on laptops
		return Wifi
	}

	if hasAnyPrefix(n, "eth", "en", "em", "ethernet", "以太网", "本地连接") {
		return Ethernet
	}

	return Unknown
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
