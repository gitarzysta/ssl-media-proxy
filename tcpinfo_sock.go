//go:build linux && !386

package main

import (
	"encoding/binary"
	"syscall"
	"time"
	"unsafe"
)

// readLink refreshes s.link from the upstream socket while it is still open
func (s *stream) readLink() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.up == nil {
		return
	}
	rc, err := s.up.SyscallConn()
	if err != nil {
		return
	}
	// struct tcp_info of linux/tcp.h, read by offset: Go's syscall.TCPInfo stops before the
	// receive counters.
	var b [232]byte
	n := uint32(len(b))
	var errno syscall.Errno
	err = rc.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_TCP, syscall.TCP_INFO,
			uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&n)), 0)
	})
	if err != nil || errno != 0 || n < 144 {
		return
	}
	le := binary.LittleEndian
	l := linkInfo{OK: true}
	l.RTT = time.Duration(le.Uint32(b[68:])) * time.Microsecond
	l.Retrans = le.Uint32(b[100:])
	l.SegsIn = le.Uint32(b[140:])
	if n >= 228 {
		l.OutOfOrder = le.Uint32(b[224:])
	}
	s.link = l
}
