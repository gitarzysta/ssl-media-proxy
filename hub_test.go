package main

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// liveStation streams AAC frames for as long as the client stays, with ICY metadata every
// 1000 bytes for a client that asks. It counts its listeners.
type liveStation struct {
	*httptest.Server
	total, now atomic.Int32
}

func newLiveStation(t *testing.T) *liveStation {
	s := &liveStation{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.total.Add(1)
		s.now.Add(1)
		defer s.now.Add(-1)
		icy := r.Header.Get("Icy-MetaData") == "1"
		if icy {
			w.Header().Set("icy-metaint", "1000")
		}
		w.Header().Set("icy-name", "Test FM")
		w.Header().Set("Content-Type", "audio/aac")
		frames := adts(1000, 9)
		sent := 0
		for i := 0; r.Context().Err() == nil; i++ {
			chunk := frames[i%len(frames)]
			if _, err := w.Write([]byte{chunk}); err != nil {
				return
			}
			if sent++; icy && sent%1000 == 0 {
				if sent == 1000 {
					w.Write(icyBlock("StreamTitle='Artist - Song';StreamUrl='';"))
				} else {
					w.Write([]byte{0})
				}
			}
			if sent%500 == 0 {
				w.(http.Flusher).Flush()
				time.Sleep(2 * time.Millisecond)
			}
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// listen reads a stream through the proxy: it checks that the audio is whole frames from
// its first byte and returns the metadata texts seen in want bytes of audio.
func listen(t *testing.T, resp *http.Response, want int) []string {
	t.Helper()
	metaint, _ := strconv.Atoi(resp.Header.Get("Icy-Metaint"))
	r := bufio.NewReader(resp.Body)
	var audio []byte
	var metas []string
	for len(audio) < want {
		n := want - len(audio)
		if metaint > 0 {
			n = metaint
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(r, chunk); err != nil {
			t.Fatalf("after %d bytes: %v", len(audio), err)
		}
		audio = append(audio, chunk...)
		if metaint > 0 {
			l, _ := r.ReadByte()
			block := make([]byte, int(l)*16)
			io.ReadFull(r, block)
			if l > 0 {
				metas = append(metas, strings.TrimRight(string(block), "\x00"))
			}
		}
	}
	for i := 0; i+27 <= len(audio); i += 27 {
		if audio[i] != 0xff || audio[i+1] != 0xf1 || audio[i+7] != 9 {
			t.Fatalf("no whole frame at byte %d: % x", i, audio[i:i+8])
		}
	}
	return metas
}

func TestClientsShareOneStationConnection(t *testing.T) {
	station := newLiveStation(t)
	_, px := testProxy(t, "http")

	a, err := through(px, station.URL+"/live", "Icy-MetaData", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Body.Close()
	if metas := listen(t, a, 27000); len(metas) != 1 || metas[0] != "StreamTitle='Artist - Song';StreamUrl='';" {
		t.Errorf("first client's metadata: %q", metas)
	}

	// The second client comes when the title has long gone by, and still gets it
	b, err := through(px, station.URL+"/live", "Icy-MetaData", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Body.Close()
	if !strings.Contains(b.Header.Get("X-Media-Proxy-Timing"), "shared") || b.Header.Get("Icy-Name") != "Test FM" {
		t.Errorf("second client's headers: %v", b.Header)
	}
	if metas := listen(t, b, 20000); len(metas) != 1 || metas[0] != "StreamTitle='Artist - Song';StreamUrl='';" {
		t.Errorf("second client's metadata: %q", metas)
	}
	listen(t, a, 27000) // the first one still plays

	// A client that wants no metadata is another kind of listener: it gets clean audio
	c, err := through(px, station.URL+"/live")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Body.Close()
	if c.Header.Get("Icy-Metaint") != "" {
		t.Errorf("metadata interval for a client that did not ask: %v", c.Header)
	}
	listen(t, c, 5000)
	if n := station.total.Load(); n != 2 {
		t.Errorf("the station saw %d connections for two with and one without metadata, want 2", n)
	}

	// When all are gone the station connection goes too, a moment later
	a.Body.Close()
	b.Body.Close()
	c.Body.Close()
	for i := 0; station.now.Load() > 0; i++ {
		if i > 300 {
			t.Fatalf("%d station connections still open after the clients left", station.now.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNoSharingWhenSwitchedOff(t *testing.T) {
	station := newLiveStation(t)
	p, px := testProxy(t, "http")
	p.cfg.share = false
	for i := 0; i < 2; i++ {
		resp, err := through(px, station.URL+"/live", "Icy-MetaData", "1")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		listen(t, resp, 5000)
	}
	if n := station.total.Load(); n != 2 {
		t.Errorf("the station saw %d connections, want 2", n)
	}
}

func TestFrameStart(t *testing.T) {
	stream := adts(10, 1)
	if at := frameStart(stream[5:], "aac"); at != 22 {
		t.Errorf("AAC: frame found at %d, want 22", at)
	}
	// MPEG-1 layer III, 128 kb/s, 44.1 kHz: 417 bytes a frame
	frame := append([]byte{0xff, 0xfb, 0x90, 0x00}, make([]byte, 413)...)
	var mp3 []byte
	for i := 0; i < 4; i++ {
		mp3 = append(mp3, frame...)
	}
	if at := frameStart(mp3[100:], "mp3"); at != 317 {
		t.Errorf("MP3: frame found at %d, want 317", at)
	}
}

// A source that delivers in lumps: a client that joins between two of them must get the
// whole last lump, not 64 KB of it, or it runs dry before the next one
func TestJoinerGetsTheLastSeconds(t *testing.T) {
	lump := adts(8000, 9) // 216 KB, more than the 64 KB (and twice that) a fixed burst kept
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/aac")
		w.Write(lump)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer station.Close()
	_, px := testProxy(t, "http")
	a, err := through(px, station.URL+"/live")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Body.Close()
	listen(t, a, len(lump))
	b, err := through(px, station.URL+"/live")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Body.Close()
	if !strings.Contains(b.Header.Get("X-Media-Proxy-Timing"), "shared") {
		t.Fatalf("the second client did not join: %v", b.Header)
	}
	got := make(chan int, 1)
	go func() {
		n, _ := io.ReadFull(b.Body, make([]byte, len(lump)))
		got <- n
	}()
	select {
	case n := <-got:
		if n != len(lump) {
			t.Errorf("the joining client got %d bytes of %d", n, len(lump))
		}
	case <-time.After(2 * time.Second):
		t.Error("the joining client did not get the whole last lump at once")
	}
}
