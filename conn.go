package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
)

// icyConn sits between Go's HTTP client and a station's connection and mends two things in
// the station's answer before the client reads it:
//
//   - SHOUTcast v1 servers answer "ICY 200 OK" instead of "HTTP/1.0 200 OK".
//   - With dechunk set, an answer in chunked transfer encoding is passed on with the
//     chunking already undone, byte by byte as it arrives. Go's own decoding hands out a
//     chunk's data only when the whole chunk is in, and some stations send a 32 KB chunk
//     in parts seconds apart: a stream at a low bit rate then reaches the radio late, in
//     lumps, and the radio runs dry. The answer gets "Connection: close", so Go never
//     reads a second answer from the same connection.
//
// Only the first answer on a connection is looked at.
type icyConn struct {
	net.Conn
	dechunk bool

	checked bool
	pre     []byte     // the mended head, and for an answer left as it is whatever followed it
	err     error      // what reading the head ended with, returned after pre
	ch      *dechunker // set when the chunking is undone here
	buf     []byte
	raw     []byte // input not yet through the dechunker
}

const maxHead = 64 << 10

func (c *icyConn) Read(p []byte) (int, error) {
	if !c.checked {
		c.checked = true
		c.readHead()
	}
	if len(c.pre) > 0 {
		n := copy(p, c.pre)
		c.pre = c.pre[n:]
		return n, nil
	}
	if c.ch == nil {
		if c.err != nil {
			err := c.err
			c.err = nil
			return 0, err
		}
		return c.Conn.Read(p)
	}
	for {
		if len(c.raw) > 0 || c.ch.state == chunkDone {
			used, n, err := c.ch.run(c.raw, p)
			c.raw = c.raw[used:]
			if n > 0 || err != nil {
				return n, err
			}
		}
		if c.err != nil {
			return 0, c.err
		}
		m, err := c.Conn.Read(c.buf[:cap(c.buf)])
		c.raw = c.buf[:m]
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF // the station went before its last chunk
			}
			c.err = err
		}
	}
}

// readHead reads the head of the answer and mends it
func (c *icyConn) readHead() {
	var got []byte
	tmp := make([]byte, 4096)
	end := -1
	for end < 0 && len(got) < maxHead {
		n, err := c.Conn.Read(tmp)
		got = append(got, tmp[:n]...)
		if end = bytes.Index(got, []byte("\r\n\r\n")); end >= 0 {
			end += 4
		} else if end = bytes.Index(got, []byte("\n\n")); end >= 0 {
			end += 2
		}
		if err != nil && end < 0 {
			c.pre, c.err = mendFirstLine(got), err
			return
		}
	}
	if end < 0 { // no end of a head in sight: not ours to mend
		c.pre = got
		return
	}
	head, rest := got[:end], got[end:]
	lines := strings.Split(strings.TrimRight(string(head), "\r\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	if strings.HasPrefix(lines[0], "ICY ") {
		lines[0] = "HTTP/1.0 " + lines[0][4:]
	}
	status := ""
	if f := strings.Fields(lines[0]); len(f) > 1 {
		status = f[1]
	}
	chunked := false
	if c.dechunk && !strings.HasPrefix(status, "1") && status != "204" && status != "304" {
		for _, l := range lines[1:] {
			name, value, _ := strings.Cut(l, ":")
			if strings.EqualFold(strings.TrimSpace(name), "Transfer-Encoding") &&
				strings.Contains(strings.ToLower(value), "chunked") {
				chunked = true
			}
		}
	}
	if chunked {
		kept := lines[:1]
		for _, l := range lines[1:] {
			name, _, _ := strings.Cut(l, ":")
			name = strings.TrimSpace(name)
			if !strings.EqualFold(name, "Transfer-Encoding") && !strings.EqualFold(name, "Connection") {
				kept = append(kept, l)
			}
		}
		lines = append(kept, "Connection: close")
		c.ch = &dechunker{}
		c.buf = make([]byte, 16<<10)
		c.raw = append(c.buf[:0], rest...)
		if len(rest) > cap(c.buf) {
			c.raw = rest
		}
		rest = nil
	}
	c.pre = append([]byte(strings.Join(lines, "\r\n")+"\r\n\r\n"), rest...)
}

// mendFirstLine does the ICY part on whatever came of a head that did not end
func mendFirstLine(b []byte) []byte {
	if bytes.HasPrefix(b, []byte("ICY ")) {
		return append([]byte("HTTP/1.0 "), b[4:]...)
	}
	return b
}

// dechunker undoes chunked transfer encoding as the bytes come: hexadecimal size,
// optional extensions, CRLF, data, CRLF; size 0 ends it, then trailer lines up to an
// empty one.
type dechunker struct {
	state     int
	size      uint64 // being read, then left of the current chunk
	digits    bool
	ext       bool
	lineEmpty bool
}

const (
	chunkSize = iota
	chunkData
	chunkDataEnd
	chunkTrailer
	chunkDone
)

var errChunk = errors.New("broken chunked encoding")

// run takes what it can of in and writes the data it carries into out
func (d *dechunker) run(in, out []byte) (used, n int, err error) {
	for used < len(in) && n < len(out) && d.state != chunkDone {
		c := in[used]
		switch d.state {
		case chunkSize:
			used++
			switch {
			case c == '\n':
				if !d.digits {
					return used, n, errChunk
				}
				if d.size == 0 {
					d.state, d.lineEmpty = chunkTrailer, true
				} else {
					d.state = chunkData
				}
				d.digits, d.ext = false, false
			case c == '\r' || d.ext:
			case c == ';':
				d.ext = true
			case c == ' ' || c == '\t':
			default:
				v := strings.IndexByte("0123456789abcdef", c|0x20)
				if v < 0 || d.size > 1<<40 {
					return used, n, errChunk
				}
				d.size, d.digits = d.size<<4|uint64(v), true
			}
		case chunkData:
			k := min(len(in)-used, len(out)-n)
			if uint64(k) > d.size {
				k = int(d.size)
			}
			copy(out[n:], in[used:used+k])
			used, n, d.size = used+k, n+k, d.size-uint64(k)
			if d.size == 0 {
				d.state = chunkDataEnd
			}
		case chunkDataEnd:
			used++
			if c == '\n' {
				d.state = chunkSize
			}
		case chunkTrailer:
			used++
			if c == '\n' {
				if d.lineEmpty {
					d.state = chunkDone
				} else {
					d.lineEmpty = true
				}
			} else if c != '\r' {
				d.lineEmpty = false
			}
		}
	}
	if d.state == chunkDone {
		err = io.EOF
	}
	return used, n, err
}
