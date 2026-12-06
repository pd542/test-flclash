package core

import (
	"time"

	"github.com/metacubex/mihomo/component/nettype"
)

type networkState struct {
	Kind      string `json:"kind"`
	Carrier   string `json:"carrier,omitempty"`
	Interface string `json:"interface,omitempty"`
	Source    string `json:"source"`
}

type networkSetParams struct {
	Kind    string `json:"kind"`
	Carrier string `json:"carrier"`
	// TTL is in seconds. 0 means the default (30 minutes), negative clears the
	// report and hands detection back to the core.
	TTL int `json:"ttl"`
}

// handleGetNetwork answers what the core currently believes the network is.
func handleGetNetwork() networkState {
	return toNetworkState(nettype.Current())
}

// handleSetNetwork takes the host's word for it. The app can read
// ConnectivityManager and TelephonyManager, which is the only way to know the
// carrier; the core cannot see it from an interface name. A report moves the
// generation, so the group picks the new member before the next dial rather
// than on its next poll.
func handleSetNetwork(params networkSetParams) (networkState, error) {
	before := nettype.Current()
	err := nettype.SetOverride(params.Kind, params.Carrier, time.Duration(params.TTL)*time.Second)
	if err != nil {
		return networkState{}, &MethodError{Code: "invalid_arguments", Message: err.Error()}
	}
	after := nettype.Current()

	// 真的换网了就把旧链路的东西一次性作废：挂着的连接、DNS 缓存、
	// 各组成员上一张网测出来的存活/延迟。少做任何一件，都要等到
	// 各自的超时或轮询周期到点才知道世界变了——这就是切换慢的来源。
	// 同值重复上报（Android 每次信号变化都会上报）不会走到这里。
	if before.Kind != after.Kind || before.Carrier != after.Carrier {
		// 关连接、清 DNS 缓存可能超过 Flutter 侧 network.set 的 2s 超时。
		// override 和世代已经在上面同步生效，组会在下一次拨号时重测；
		// 剩下的清理放到后台做，别让一次成功的上报被 App 记成失败。
		go handleResetNetwork()
	}

	return toNetworkState(after), nil
}

func toNetworkState(snapshot nettype.Snapshot) networkState {
	return networkState{
		Kind:      string(snapshot.Kind),
		Carrier:   snapshot.Carrier,
		Interface: snapshot.Interface,
		Source:    snapshot.Source,
	}
}
