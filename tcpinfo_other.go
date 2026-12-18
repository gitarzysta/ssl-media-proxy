//go:build !linux || 386

package main

// readLink: only Linux tells this much about a connection (and the 386 port has no plain getsockopt call)
func (s *stream) readLink() {}
