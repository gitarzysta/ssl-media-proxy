package main

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strings"
	"testing"
	"time"
)

func TestDechunker(t *testing.T) {
	body := bytes.Repeat([]byte("audio frame "), 3000)
	var enc bytes.Buffer
	for rest := body; len(rest) > 0; {
		n := min(len(rest), 5000)
		fmt.Fprintf(&enc, "%X;name=value\r\n", n)
		enc.Write(rest[:n])
		enc.WriteString("\r\n")
		rest = rest[n:]
	}
	enc.WriteString("0\r\nX-Trailer: yes\r\n\r\n")
	in := enc.Bytes()

	// in pieces of every size, and out in pieces of every size
	r := rand.New(rand.NewSource(1))
	for round := 0; round < 50; round++ {
		d := &dechunker{}
		var got []byte
		rest := in
		var err error
		for err == nil {
			piece := rest[:min(len(rest), 1+r.Intn(7000))]
			rest = rest[len(piece):]
			for len(piece) > 0 && err == nil {
				out := make([]byte, 1+r.Intn(9000))
				var used, n int
				used, n, err = d.run(piece, out)
				got = append(got, out[:n]...)
				piece = piece[used:]
			}
			if len(rest) == 0 && err == nil {
				_, _, err = d.run(nil, make([]byte, 1))
				break
			}
		}
		if err != io.EOF || !bytes.Equal(got, body) {
			t.Fatalf("round %d: %v, %d bytes of %d", round, err, len(got), len(body))
		}
	}

	if _, _, err := (&dechunker{}).run([]byte("zz\r\n"), make([]byte, 10)); err != errChunk {
		t.Errorf("a size that is not hexadecimal: %v", err)
	}
}

// A station that sends a 32 KB chunk in two halves, seconds apart: the first half must
// reach the client at once, not with the second
func TestChunkedStreamPassesOnAtOnce(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	release := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.Read(make([]byte, 4096))
		half := bytes.Repeat([]byte{0xab}, 16384)
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: audio/aac\r\nTransfer-Encoding: chunked\r\nConnection: keep-alive\r\n\r\n8000\r\n")
		c.Write(half)
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		c.Write(half)
		io.WriteString(c, "\r\n")
		time.Sleep(time.Second)
	}()
	_, px := testProxy(t, "http")
	resp, err := through(px, "http://"+ln.Addr().String()+"/live")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Transfer-Encoding") != "" || len(resp.TransferEncoding) > 0 {
		t.Errorf("the answer is still marked chunked: %v", resp.TransferEncoding)
	}
	got := make([]byte, 16384)
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(resp.Body, got)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first half of the chunk did not come before the second was sent")
	}
	close(release)
	if !bytes.Equal(got, bytes.Repeat([]byte{0xab}, 16384)) {
		t.Error("the data came out changed")
	}
}

// Only the first answer, and an "ICY 200 OK" one too, is mended
func TestICYHeadMended(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	go func() {
		io.WriteString(b, "ICY 200 OK\r\nicy-name:Old\r\n\r\nmp3")
		b.Close()
	}()
	c := &icyConn{Conn: a, dechunk: true}
	all, _ := io.ReadAll(c)
	if !strings.HasPrefix(string(all), "HTTP/1.0 200 OK\r\n") || !strings.HasSuffix(string(all), "\r\n\r\nmp3") {
		t.Errorf("got %q", all)
	}
}
