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
	err := nettype.SetOverride(params.Kind, params.Carrier, time.Duration(params.TTL)*time.Second)
	if err != nil {
		return networkState{}, &MethodError{Code: "invalid_arguments", Message: err.Error()}
	}
	return toNetworkState(nettype.Current()), nil
}

func toNetworkState(snapshot nettype.Snapshot) networkState {
	return networkState{
		Kind:      string(snapshot.Kind),
		Carrier:   snapshot.Carrier,
		Interface: snapshot.Interface,
		Source:    snapshot.Source,
	}
}
