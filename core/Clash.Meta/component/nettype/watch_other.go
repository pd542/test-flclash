//go:build !linux

package nettype

// StartWatcher is a no-op where there is no rtnetlink to subscribe to. Groups
// still notice a switch, just on the poll interval instead of as an event.
func StartWatcher() {}
