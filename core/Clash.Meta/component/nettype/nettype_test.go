package nettype

import (
	"slices"
	"testing"
)

func TestParseKey(t *testing.T) {
	tests := []struct {
		key     string
		kind    Kind
		carrier string
	}{
		{"wifi", Wifi, ""},
		{"Wi-Fi", Wifi, ""},
		{"wlan", Wifi, ""},
		{"无线", Wifi, ""},
		{"cellular", Cellular, ""},
		{"mobile", Cellular, ""},
		{"5G", Cellular, ""},
		{"ethernet", Ethernet, ""},
		{"有线", Ethernet, ""},
		{"cellular-unicom", Cellular, "unicom"},
		{"cellular-telecom", Cellular, "telecom"},
		{"unicom", Unknown, "unicom"},
		{"联通", Unknown, "unicom"},
		{"电信", Unknown, "telecom"},
		{"移动", Unknown, "cmcc"},
		{"cmcc", Unknown, "cmcc"},
		{"", Unknown, ""},
		{"nonsense", Unknown, "nonsense"},
	}

	for _, tt := range tests {
		kind, carrier := ParseKey(tt.key)
		if kind != tt.kind || carrier != tt.carrier {
			t.Errorf("ParseKey(%q) = (%q, %q), want (%q, %q)", tt.key, kind, carrier, tt.kind, tt.carrier)
		}
	}
}

func TestSnapshotKeysOrder(t *testing.T) {
	snapshot := Snapshot{Kind: Cellular, Carrier: "unicom"}

	got := snapshot.Keys()
	want := []string{"cellular-unicom", "unicom", "cellular"}
	if !slices.Equal(got, want) {
		t.Errorf("Keys() = %v, want %v", got, want)
	}

	if s := snapshot.String(); s != "cellular-unicom" {
		t.Errorf("String() = %q", s)
	}
}

func TestSnapshotKeysWithoutCarrier(t *testing.T) {
	snapshot := Snapshot{Kind: Wifi}

	got := snapshot.Keys()
	want := []string{"wifi"}
	if !slices.Equal(got, want) {
		t.Errorf("Keys() = %v, want %v", got, want)
	}
}

func TestClassify(t *testing.T) {
	tests := map[string]Kind{
		"wlan0":       Wifi,
		"wlp3s0":      Wifi,
		"rmnet_data0": Cellular,
		"ccmni0":      Cellular,
		"pdp_ip0":     Cellular,
		"eth0":        Ethernet,
		"enp0s3":      Ethernet,
		// Tunnels are never "the current network": in TUN mode the default route
		// points at one of these.
		"Meta":     Unknown,
		"tun0":     Unknown,
		"utun3":    Unknown,
		"wg0":      Unknown,
		"docker0":  Unknown,
		"lo":       Unknown,
		"":         Unknown,
		"weirddev": Unknown,
	}

	for name, want := range tests {
		if got := classify(name); got != want {
			t.Errorf("classify(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestSetOverride(t *testing.T) {
	t.Cleanup(ClearOverride)

	if err := SetOverride("cellular", "联通", 0); err != nil {
		t.Fatalf("SetOverride: %v", err)
	}

	snapshot := Current()
	if snapshot.Kind != Cellular || snapshot.Carrier != "unicom" || snapshot.Source != "api" {
		t.Errorf("Current() = %+v, want cellular/unicom from api", snapshot)
	}

	ClearOverride()
	if _, ok := Override(); ok {
		t.Error("Override() still set after ClearOverride")
	}
}

func TestSetOverrideInfersCellularFromCarrier(t *testing.T) {
	t.Cleanup(ClearOverride)

	if err := SetOverride("", "telecom", 0); err != nil {
		t.Fatalf("SetOverride: %v", err)
	}

	snapshot, ok := Override()
	if !ok {
		t.Fatal("Override() not set")
	}
	if snapshot.Kind != Cellular || snapshot.Carrier != "telecom" {
		t.Errorf("override = %+v, want cellular/telecom", snapshot)
	}
}

func TestSetOverrideRejectsUnknown(t *testing.T) {
	t.Cleanup(ClearOverride)

	if err := SetOverride("carrier-pigeon", "", 0); err == nil {
		t.Error("SetOverride accepted an unknown kind")
	}
}

func TestGenerationMovesWhenTheAnswerChanges(t *testing.T) {
	t.Cleanup(ClearOverride)

	if err := SetOverride("wifi", "", 0); err != nil {
		t.Fatalf("SetOverride: %v", err)
	}
	before := Generation()

	if err := SetOverride("cellular", "unicom", 0); err != nil {
		t.Fatalf("SetOverride: %v", err)
	}
	if Generation() == before {
		t.Error("generation did not move when the reported network changed")
	}

	// Clearing is a change too: the group has to go back to detection.
	before = Generation()
	ClearOverride()
	if Generation() == before {
		t.Error("generation did not move when the override was cleared")
	}
}

func TestRefreshKeepsTheOverride(t *testing.T) {
	t.Cleanup(ClearOverride)

	if err := SetOverride("cellular", "telecom", 0); err != nil {
		t.Fatalf("SetOverride: %v", err)
	}

	// The host knows the carrier; a route event must not overwrite that with a
	// bare interface guess.
	snapshot := Refresh()
	if snapshot.Carrier != "telecom" || snapshot.Source != "api" {
		t.Errorf("Refresh() = %+v, want the api override to survive", snapshot)
	}
}

func TestRepeatingTheSameReportDoesNotMoveGeneration(t *testing.T) {
	t.Cleanup(ClearOverride)

	if err := SetOverride("wifi", "", 0); err != nil {
		t.Fatalf("SetOverride: %v", err)
	}
	before := Generation()

	// Android reports on every network callback; a repeat is not a switch.
	if err := SetOverride("wifi", "", 0); err != nil {
		t.Fatalf("SetOverride: %v", err)
	}
	if Generation() != before {
		t.Error("generation moved on a repeated report")
	}
}
