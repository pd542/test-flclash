//go:build linux

package nettype

import (
	"sync"
	"time"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"

	"github.com/metacubex/mihomo/log"
)

// Anything that can move the default route or bring an interface up or down.
const rtnlGroups = unix.RTMGRP_LINK |
	unix.RTMGRP_IPV4_IFADDR | unix.RTMGRP_IPV6_IFADDR |
	unix.RTMGRP_IPV4_ROUTE | unix.RTMGRP_IPV6_ROUTE

// switchSettle merges the burst of messages a single switch produces (link
// down, address gone, route deleted, ...) into one detection.
const switchSettle = 60 * time.Millisecond

var watchOnce sync.Once

// StartWatcher subscribes to route and link changes. It is a no-op on platforms
// without rtnetlink, where the group falls back to polling.
func StartWatcher() {
	watchOnce.Do(func() {
		go watchLoop()
	})
}

func watchLoop() {
	warned := false
	for {
		err := watch()
		if err != nil {
			if !warned {
				log.Warnln("[Network] route watch unavailable (%v), falling back to polling", err)
				warned = true
			}
			time.Sleep(5 * time.Second)
			continue
		}
	}
}

func watch() error {
	conn, err := netlink.Dial(unix.NETLINK_ROUTE, &netlink.Config{Groups: rtnlGroups})
	if err != nil {
		return err
	}
	defer conn.Close()

	for {
		if _, err := conn.Receive(); err != nil {
			return err
		}

		// Drain whatever else this switch produced, then re-detect once.
		_ = conn.SetReadDeadline(time.Now().Add(switchSettle))
		for {
			if _, err := conn.Receive(); err != nil {
				break
			}
		}
		_ = conn.SetReadDeadline(time.Time{})

		Refresh()
	}
}
