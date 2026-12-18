package main

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// A proxy that fetches whatever it is asked to can be turned on others: one client asking
// for a station a thousand times makes a thousand connections to it. Radios need about one
// stream each, so the limits can be low: streams at once per client and in all, and new
// requests per client in a minute.
type limits struct {
	perClient int // streams one client may have open; 0 for no limit
	total     int // streams in all
	perMinute int // requests one client may start in a minute

	mu     sync.Mutex
	open   map[string]int
	all    int
	starts map[string][]time.Time
}

// enter counts a request of the client in. It returns the function that counts it out
// again, or the status and the reason for refusing it.
func (l *limits) enter(remote string) (leave func(), status int, why string) {
	client, _, err := net.SplitHostPort(remote)
	if err != nil {
		client = remote
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open == nil {
		l.open, l.starts = map[string]int{}, map[string][]time.Time{}
	}
	if l.perMinute > 0 {
		recent := l.starts[client]
		for len(recent) > 0 && now.Sub(recent[0]) > time.Minute {
			recent = recent[1:]
		}
		if len(recent) >= l.perMinute {
			l.starts[client] = recent
			return nil, http.StatusTooManyRequests, "too many requests from this client in a minute"
		}
		l.starts[client] = append(recent, now)
		if len(l.starts) > 4096 { // clients long gone
			for c, t := range l.starts {
				if len(t) == 0 || now.Sub(t[len(t)-1]) > time.Minute {
					delete(l.starts, c)
				}
			}
		}
	}
	if l.perClient > 0 && l.open[client] >= l.perClient {
		return nil, http.StatusTooManyRequests, "too many streams open for this client"
	}
	if l.total > 0 && l.all >= l.total {
		return nil, http.StatusServiceUnavailable, "the proxy is at its limit of streams"
	}
	l.open[client]++
	l.all++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.all--
			if l.open[client]--; l.open[client] <= 0 {
				delete(l.open, client)
			}
			l.mu.Unlock()
		})
	}, 0, ""
}
