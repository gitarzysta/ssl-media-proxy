package main

import (
	"fmt"
	"time"
)

// linkInfo is what the kernel knows about the upstream connection. The stream comes towards
// us, so the telling numbers are on the receiving side: segments that arrived out of order
// mean packets were lost or reordered on the way from the station.
type linkInfo struct {
	OK         bool          `json:"ok"`
	RTT        time.Duration `json:"rtt"`
	SegsIn     uint32        `json:"segsIn"`
	OutOfOrder uint32        `json:"outOfOrder"`
	Retrans    uint32        `json:"retrans"` // our own resends (requests, almost nothing)
}

func (l linkInfo) String() string {
	if !l.OK {
		return "link unknown"
	}
	return fmt.Sprintf("rtt %s, %d segments in, %d out of order", l.RTT.Round(100*time.Microsecond), l.SegsIn, l.OutOfOrder)
}
