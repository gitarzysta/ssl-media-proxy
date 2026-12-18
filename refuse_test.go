package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// What cannot be played is refused with a status that says what kind of trouble it is,
// and the reason in the status line and a header.
func TestRefusals(t *testing.T) {
	flacInit := func() []byte {
		stsd := mp4Box("stsd", be32(0, 1), mp4Box("fLaC", make([]byte, 28)))
		trak := mp4Box("trak", mp4Box("tkhd", be32(0, 0, 0, 1), make([]byte, 60)), mp4Box("mdia", mp4Box("minf", mp4Box("stbl", stsd))))
		return append(mp4Box("ftyp", []byte("cmfc")), mp4Box("moov", trak)...)
	}
	hlsType := "application/vnd.apple.mpegurl"
	cases := []struct {
		name, path string
		status     int
		reason     string
	}{
		{"FLAC in fragmented MP4", "/flac.m3u8", 415, "FLAC in MP4 segments"},
		{"sample encryption", "/drm.m3u8", 402, "encrypted stream (SAMPLE-AES)"},
		{"byte ranges", "/ranges.m3u8", 501, "HLS with byte-range segments"},
		{"variant playlist missing", "/master.m3u8", 502, "variant playlist: the station answered 404 Not Found"},
		{"segments are not audio", "/text.m3u8", 415, "no AAC or MP3 audio in the segments"},
		{"a web page", "/gone", 410, "a web page, not a stream"},
		{"a trickle", "/trickle", 504, "trickle: 25 B/s"},
	}
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flac.m3u8":
			w.Header().Set("Content-Type", hlsType)
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MAP:URI=\"flacinit.mp4\"\n#EXTINF:4,\nflacseg.m4s\n")
		case "/flacinit.mp4":
			w.Write(flacInit())
		case "/flacseg.m4s":
			w.Write(mp4Segment(1))
		case "/drm.m3u8":
			w.Header().Set("Content-Type", hlsType)
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://key\"\n#EXTINF:4,\nseg.ts\n")
		case "/ranges.m3u8":
			w.Header().Set("Content-Type", hlsType)
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n#EXT-X-BYTERANGE:1000@0\nall.ts\n")
		case "/master.m3u8":
			w.Header().Set("Content-Type", hlsType)
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000\nmissing.m3u8\n")
		case "/text.m3u8":
			w.Header().Set("Content-Type", hlsType)
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nwords.aac\n")
		case "/words.aac":
			io.WriteString(w, "this is not audio")
		case "/gone":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, "<html><body>This station has moved</body></html>")
		case "/trickle":
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Write(make([]byte, 100))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer station.Close()
	_, px := testProxy(t, "http")
	for _, c := range cases {
		resp, err := through(px, station.URL+c.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := fmt.Sprintf("%d %s", c.status, c.reason)
		if resp.Status != want || resp.Header.Get("X-Media-Proxy-Reason") != c.reason || !strings.Contains(string(body), c.reason) {
			t.Errorf("%s: status %q, header %q, body %q; want %q", c.name, resp.Status, resp.Header.Get("X-Media-Proxy-Reason"), body, want)
		}
	}
}

// A refusal is repeated for a while without the station being asked again
func TestRefusalIsRemembered(t *testing.T) {
	var asked atomic.Int32
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>gone</html>")
	}))
	defer station.Close()
	p, px := testProxy(t, "http")
	p.refusals.keep = 300 * time.Millisecond
	for i := 0; i < 4; i++ {
		resp, err := through(px, station.URL+"/live")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusGone || (resp.Header.Get("X-Media-Proxy-Remembered") == "1") != (i > 0) {
			t.Errorf("request %d: %s, remembered %q", i, resp.Status, resp.Header.Get("X-Media-Proxy-Remembered"))
		}
	}
	// twice for the first request: as the client asked, and once more as a player
	if n := asked.Load(); n != 2 {
		t.Errorf("the station was asked %d times for four requests in a row, want 2", n)
	}
	time.Sleep(350 * time.Millisecond)
	resp, err := through(px, station.URL+"/live")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if n := asked.Load(); n != 4 {
		t.Errorf("after the memory ran out the station was asked %d times in all, want 4", n)
	}
}

// A SHOUTcast server sends its status page to browsers and the stream to players
func TestWebPageForBrowsersOnly(t *testing.T) {
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.UserAgent(), "Mozilla") && r.URL.Path == "/v2" { // version 2 sends browsers on
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Location", "index.html?sid=1")
			w.WriteHeader(http.StatusFound)
			return
		}
		if strings.HasPrefix(r.UserAgent(), "Mozilla") {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html>SHOUTcast Administrator</html>")
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", "5")
		io.WriteString(w, "audio")
	}))
	defer station.Close()
	_, px := testProxy(t, "http")
	for _, path := range []string{"/", "/v2"} {
		resp, err := through(px, station.URL+path, "User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Chrome/146.0.0.0 Safari/537.36")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "audio" {
			t.Errorf("%s: got %s %q", path, resp.Status, body)
		}
	}
}
