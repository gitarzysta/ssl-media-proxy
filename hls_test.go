package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// adts makes n AAC frames with recognisable payloads
func adts(n int, mark byte) []byte {
	var out []byte
	for i := 0; i < n; i++ {
		size := 7 + 20
		out = append(out, 0xff, 0xf1, 0x50, 0x80|byte(size>>11), byte(size>>3), byte(size<<5)|0x1f, 0xfc)
		out = append(out, bytes.Repeat([]byte{mark}, 20)...)
	}
	return out
}

// id3 makes an ID3v2 tag of the given body size
func id3(size int) []byte {
	return append([]byte{'I', 'D', '3', 4, 0, 0, byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f), byte(size >> 7 & 0x7f), byte(size & 0x7f)}, make([]byte, size)...)
}

// ts packs an elementary stream into a transport stream: PAT, PMT, then PES packets
func ts(es []byte, streamType byte) []byte {
	var out []byte
	packet := func(pid int, start bool, payload []byte) {
		for first := true; first || len(payload) > 0; first = false {
			p := make([]byte, 0, tsPacket)
			b1 := byte(pid >> 8)
			if start && first {
				b1 |= 0x40
			}
			n := min(len(payload), tsPacket-4)
			if n == tsPacket-4 {
				p = append(p, 0x47, b1, byte(pid), 0x10)
			} else { // stuffing goes in an adaptation field
				stuff := tsPacket - 4 - n - 1
				p = append(p, 0x47, b1, byte(pid), 0x30, byte(stuff))
				if stuff > 0 {
					p = append(p, 0)
					p = append(p, bytes.Repeat([]byte{0xff}, stuff-1)...)
				}
			}
			p = append(p, payload[:n]...)
			payload = payload[n:]
			out = append(out, p...)
		}
	}
	pat := []byte{0, 0x00, 0xb0, 13, 0, 1, 0xc1, 0, 0, 0, 1, 0xe1, 0x00, 0, 0, 0, 0}
	pmt := []byte{0, 0x02, 0xb0, 28, 0, 1, 0xc1, 0, 0, 0xe1, 0x01, 0xf0, 0,
		0x1b, 0xe1, 0x02, 0xf0, 0, // a video track first
		streamType, 0xe1, 0x01, 0xf0, 0,
		0x15, 0xe1, 0x03, 0xf0, 0, // timed metadata
		0, 0, 0, 0}
	packet(0, true, pat)
	packet(0x100, true, pmt)
	title := []byte("\x03On the TS track")
	tag := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, byte(10 + len(title)), 'T', 'I', 'T', '2', 0, 0, 0, byte(len(title)), 0, 0}, title...)
	packet(0x103, true, append([]byte{0, 0, 1, 0xbd, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}, tag...))
	for len(es) > 0 {
		n := min(len(es), 15*27) // whole frames, as real streams pack them
		pes := append([]byte{0, 0, 1, 0xc0, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}, es[:n]...)
		packet(0x102, true, bytes.Repeat([]byte{0xaa}, 100)) // video, to be dropped
		packet(0x101, true, pes)
		es = es[n:]
	}
	return out
}

func TestTSDemux(t *testing.T) {
	want := adts(40, 7)
	d := newTSDemux()
	stream := ts(want, 0x0f)
	// in two parts, as two segments
	half := len(stream) / 2 / tsPacket * tsPacket
	got := append(d.feed(stream[:half]), d.feed(stream[half:])...)
	if d.codec != "aac" || !bytes.Equal(got, want) {
		t.Errorf("codec %q, %d bytes out of %d", d.codec, len(got), len(want))
	}
	// joined in the middle: nothing comes out before the first whole PES packet
	d = newTSDemux()
	d.feed(stream[:2*tsPacket]) // the tables
	if got := d.feed(stream[half:]); len(got) == 0 || got[0] != 0xff || got[1] != 0xf1 {
		t.Errorf("a stream joined in the middle starts with % x", got[:min(8, len(got))])
	}
	d = newTSDemux()
	d.feed(ts(want, 0x03))
	if d.codec != "mp3" {
		t.Errorf("MPEG audio seen as %q", d.codec)
	}
}

func TestStripID3(t *testing.T) {
	audio := adts(3, 1)
	seg := append(append(id3(300), id3(5)...), audio...)
	seg = append(seg, append([]byte("TAG"), make([]byte, 125)...)...)
	if got := stripID3(seg); !bytes.Equal(got, audio) {
		t.Errorf("%d bytes left of %d", len(got), len(audio))
	}
}

func TestPickVariant(t *testing.T) {
	cases := map[string]string{
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=48000,CODECS=\"mp4a.40.5\"\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\nhigh.m3u8\n":                                     "high.m3u8",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,CODECS=\"avc1.4d401f,mp4a.40.2\"\nvideo.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=96000,CODECS=\"mp4a.40.2\"\naudio.m3u8\n": "audio.m3u8",
		"#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"x, y\",DEFAULT=YES,URI=\"track.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,AUDIO=\"a\"\nvideo.m3u8\n":     "track.m3u8",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720\nbig.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=500000,RESOLUTION=640x360\nsmall.m3u8\n":                                     "small.m3u8",
		"#EXTM3U\n#EXT-X-STREAM-INF:\nhttps://other.example.com/a/playlist.m3u8?session=1\n":                                                                                                  "https://other.example.com/a/playlist.m3u8?session=1",
	}
	for in, want := range cases {
		if got := pickVariant([]byte(in)); got != want {
			t.Errorf("picked %q, want %q from\n%s", got, want, in)
		}
	}
}

// hlsStation serves a master playlist, a media playlist that grows by one segment with
// every request, and the segments made by seg(i).
func hlsStation(t *testing.T, media func(first, count int) string, seg func(i int) []byte) *httptest.Server {
	var loads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/radio/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// an address without the scheme, as some stations write them
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\"\n//%s/radio/media.m3u8\n", r.Host)
		case r.URL.Path == "/radio/media.m3u8":
			n := int(loads.Add(1))
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, media(n, 4))
		case strings.HasPrefix(r.URL.Path, "/radio/seg"):
			var i int
			fmt.Sscanf(r.URL.Path, "/radio/seg%d", &i)
			w.Header().Set("Content-Type", "binary/octet-stream") // a wrong label must not matter
			w.Write(seg(i))
		case r.URL.Path == "/radio/key":
			w.Write([]byte("0123456789abcdef"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// readFrames reads n AAC frames from the folded stream and returns their marks
func readFrames(t *testing.T, r io.Reader, n int) []byte {
	var marks []byte
	frame := make([]byte, 27)
	for i := 0; i < n; i++ {
		if _, err := io.ReadFull(r, frame); err != nil {
			t.Fatalf("after %d frames: %v", i, err)
		}
		if frame[0] != 0xff || frame[1] != 0xf1 {
			t.Fatalf("frame %d does not start with an ADTS header: % x", i, frame[:8])
		}
		marks = append(marks, frame[7])
	}
	return marks
}

func TestLiveHLSBecomesOneStream(t *testing.T) {
	media := func(first, count int) string {
		s := fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
		for i := first; i < first+count; i++ {
			s += fmt.Sprintf("#EXTINF:1.0,\nseg%d.aac\n", i)
		}
		return s
	}
	station := hlsStation(t, media, func(i int) []byte { return append(id3(40), adts(2, byte(i))...) })
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/radio/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "audio/aac" {
		t.Fatalf("content type %q", ct)
	}
	// The first playlist has segments 1-4, 4 s of audio: the stream is joined at its
	// beginning, as it does not reach back 12 s; later playlists add 5, 6, ...
	got := readFrames(t, resp.Body, 12)
	want := []byte{1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6}
	if !bytes.Equal(got, want) {
		t.Errorf("segments came as %v, want %v", got, want)
	}
}

func TestEncryptedTSRecordingEnds(t *testing.T) {
	key := []byte("0123456789abcdef")
	media := func(int, int) string {
		return "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n" +
			"#EXTINF:1,\nseg7.ts\n#EXTINF:1,\nseg8.ts\n#EXT-X-ENDLIST\n"
	}
	station := hlsStation(t, media, func(i int) []byte {
		plain := ts(adts(30, byte(i)), 0x0f)
		pad := aes.BlockSize - len(plain)%aes.BlockSize
		plain = append(plain, bytes.Repeat([]byte{byte(pad)}, pad)...)
		iv := make([]byte, 16)
		iv[15] = byte(i) // no IV in the playlist: the sequence number
		block, _ := aes.NewCipher(key)
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(plain, plain)
		return plain
	})
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/radio/media.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	want := append(adts(30, 7), adts(30, 8)...)
	if resp.Header.Get("Content-Type") != "audio/aac" || !bytes.Equal(body, want) {
		t.Errorf("%s, %d bytes, want %d", resp.Header.Get("Content-Type"), len(body), len(want))
	}
}

// A plain list of stations is not HLS and goes to the client as it came; so does HLS the
// proxy cannot convert when it is told to pass such things on.
func TestOtherPlaylistsPassThrough(t *testing.T) {
	for name, text := range map[string]string{
		"ranges":   "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MAP:URI=\"all.mp4\",BYTERANGE=\"600@0\"\n#EXTINF:4,\n#EXT-X-BYTERANGE:1000@600\nall.mp4\n",
		"stations": "#EXTM3U\n#EXTINF:-1,Some station\nhttp://station.example.com/live\n",
	} {
		station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, text)
		}))
		p, px := testProxy(t, "http")
		p.cfg.passthrough = true
		resp, err := through(px, station.URL+"/list.m3u8")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		station.Close()
		if string(body) != text || resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" {
			t.Errorf("%s: got %s %q", name, resp.Header.Get("Content-Type"), body)
		}
	}
}

func TestID3Title(t *testing.T) {
	frame := func(id string, data []byte) []byte {
		n := len(data)
		return append([]byte{id[0], id[1], id[2], id[3], 0, 0, byte(n >> 7), byte(n & 0x7f), 0, 0}, data...)
	}
	tag := func(frames ...[]byte) []byte {
		body := bytes.Join(frames, nil)
		n := len(body)
		return append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, byte(n >> 7), byte(n & 0x7f)}, body...)
	}
	utf16le := []byte{1, 0xff, 0xfe, 'Z', 0, 0x42, 0x01, 'o', 0, 't', 0, 'e', 0} // "Złote"
	cases := []struct {
		tag  []byte
		want string
	}{
		{tag(frame("PRIV", []byte("com.apple.streaming.transportStreamTimestamp\x00\x00\x00\x00\x00\x00\x00\x00\x00")), frame("TIT2", []byte("\x03Modern Love\x00")), frame("TPE1", []byte("\x00David Bowie"))), "David Bowie - Modern Love"},
		{tag(frame("TIT2", utf16le)), "Złote"},
		{tag(frame("TIT2", []byte{0, 'C', 'a', 'f', 0xe9})), "Café"},
		{tag(frame("PRIV", []byte("x\x00y"))), ""},
	}
	for _, c := range cases {
		if got := id3Title(append(c.tag, adts(1, 0)...)); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

func TestExtinfTitle(t *testing.T) {
	for in, want := range map[string]string{
		"Alex Januschewsky - The Last Junior":                            "Alex Januschewsky - The Last Junior",
		`title="Modern Love",artist="David Bowie",url="song_spot=\"M\""`: "David Bowie - Modern Love",
		`title="",artist=""`:                                             "",
		"no desc":                                                        "",
		"":                                                               "",
		"10.0":                                                           "",
	} {
		if got := extinfTitle(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// A client that asks for ICY metadata gets the titles of the segments in the stream
func TestHLSTitlesAsICY(t *testing.T) {
	media := func(int, int) string {
		return "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n" +
			"#EXTINF:1,First - Song\nseg1.aac\n#EXTINF:1,First - Song\nseg2.aac\n#EXTINF:1,Second - Song\nseg3.aac\n#EXT-X-ENDLIST\n"
	}
	// 700 frames of 27 bytes: more than one metadata interval in each segment
	station := hlsStation(t, media, func(i int) []byte { return adts(700, byte(i)) })
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/radio/media.m3u8", "Icy-MetaData", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Icy-Metaint") != "16000" {
		t.Fatalf("icy-metaint: %q", resp.Header.Get("Icy-Metaint"))
	}
	body, _ := io.ReadAll(resp.Body)
	var audio []byte
	var titles []string
	for len(body) > 0 {
		n := min(len(body), 16000)
		audio, body = append(audio, body[:n]...), body[n:]
		if len(body) == 0 {
			break
		}
		m := int(body[0]) * 16
		if m > 0 {
			titles = append(titles, strings.TrimRight(string(body[1:1+m]), "\x00"))
		}
		body = body[1+m:]
	}
	want := append(append(adts(700, 1), adts(700, 2)...), adts(700, 3)...)
	if !bytes.Equal(audio, want) {
		t.Errorf("audio: %d bytes, want %d", len(audio), len(want))
	}
	if fmt.Sprint(titles) != "[StreamTitle='First - Song'; StreamTitle='Second - Song';]" {
		t.Errorf("titles: %q", titles)
	}
}

func TestTSMetadataTrack(t *testing.T) {
	// a transport stream with an ID3 track next to the audio
	stream := ts(adts(30, 1), 0x0f)
	d := newTSDemux()
	d.feed(stream)
	if d.title != "On the TS track" {
		t.Errorf("title %q", d.title)
	}
}

// mp4Box wraps content in a box
func mp4Box(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	out := []byte{byte((len(body) + 8) >> 24), byte((len(body) + 8) >> 16), byte((len(body) + 8) >> 8), byte(len(body) + 8)}
	return append(append(out, kind...), body...)
}

func be32(v ...uint32) []byte {
	var out []byte
	for _, x := range v {
		out = append(out, byte(x>>24), byte(x>>16), byte(x>>8), byte(x))
	}
	return out
}

// mp4Init is an initialisation segment with one AAC-LC stereo 44.1 kHz track, number 1
func mp4Init() []byte {
	esds := mp4Box("esds", be32(0), []byte{0x03, 0x19, 0, 1, 0, 0x04, 0x11, 0x40, 0x15}, make([]byte, 11), []byte{0x05, 0x02, 0x12, 0x10, 0x06, 0x01, 0x02})
	mp4a := mp4Box("mp4a", make([]byte, 28), esds)
	stsd := mp4Box("stsd", be32(0, 1), mp4a)
	tkhd := mp4Box("tkhd", be32(0, 0, 0, 1), make([]byte, 60))
	trak := mp4Box("trak", tkhd, mp4Box("mdia", mp4Box("minf", mp4Box("stbl", stsd))))
	return append(mp4Box("ftyp", []byte("cmfc")), mp4Box("moov", trak, mp4Box("mvex", mp4Box("trex", be32(0, 1, 1, 0, 0, 0))))...)
}

// mp4Segment is a media segment with the frames given, each mark filling a frame of 20 bytes
func mp4Segment(marks ...byte) []byte {
	sizes := []uint32{0x000201, uint32(len(marks)), 0} // flags: data offset and sizes; count; data offset, set below
	var data []byte
	for _, m := range marks {
		sizes = append(sizes, 20)
		data = append(data, bytes.Repeat([]byte{m}, 20)...)
	}
	build := func() []byte {
		tfhd := mp4Box("tfhd", be32(0x020000, 1))
		return mp4Box("moof", mp4Box("mfhd", be32(0, 1)), mp4Box("traf", tfhd, mp4Box("trun", be32(sizes...))))
	}
	sizes[2] = uint32(len(build()) + 8) // from the start of the moof to the content of the mdat
	return append(append(mp4Box("styp", []byte("cmfc")), build()...), mp4Box("mdat", data)...)
}

func TestMP4Frames(t *testing.T) {
	track, err := parseMP4Init(mp4Init())
	if err != nil {
		t.Fatal(err)
	}
	if track.id != 1 || track.profile != 1 || track.freqIndex != 4 || track.channels != 2 {
		t.Fatalf("track read as %+v", track)
	}
	got, _, err := track.frames(mp4Segment(5, 6))
	// profile LC, 44.1 kHz, stereo, 27 bytes
	want := append(append([]byte{0xff, 0xf1, 0x50, 0x80, 0x03, 0x7f, 0xfc}, bytes.Repeat([]byte{5}, 20)...),
		append([]byte{0xff, 0xf1, 0x50, 0x80, 0x03, 0x7f, 0xfc}, bytes.Repeat([]byte{6}, 20)...)...)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("%v\n got % x\nwant % x", err, got, want)
	}
	if n := frameLen(got, "aac"); n != 27 {
		t.Errorf("the frame's own length field says %d", n)
	}
}

func TestFragmentedMP4HLS(t *testing.T) {
	media := func(int, int) string {
		return "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"seg0.mp4\"\n" +
			"#EXTINF:1,\nseg1.m4s\n#EXTINF:1,\nseg2.m4s\n#EXT-X-ENDLIST\n"
	}
	station := hlsStation(t, media, func(i int) []byte {
		if i == 0 {
			return mp4Init()
		}
		return mp4Segment(byte(i), byte(i))
	})
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/radio/media.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "audio/aac" {
		t.Fatalf("content type %q", ct)
	}
	if got := readFrames(t, resp.Body, 4); !bytes.Equal(got, []byte{1, 1, 2, 2}) {
		t.Errorf("frames came as %v", got)
	}
}

// Some servers open a new session for every playlist request and number every playlist
// from 1 again, while the window moves on: the segments are found by name
func TestHLSSequenceNumberThatNeverMoves(t *testing.T) {
	media := func(first, count int) string {
		s := "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n"
		for i := first; i < first+count; i++ {
			s += fmt.Sprintf("#EXTINF:1.0,\nseg%d.aac?session=%d\n", i, first)
		}
		return s
	}
	station := hlsStation(t, media, func(i int) []byte { return adts(2, byte(i)) })
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/radio/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := readFrames(t, resp.Body, 10)
	want := []byte{1, 1, 2, 2, 3, 3, 4, 4, 5, 5}
	if !bytes.Equal(got, want) {
		t.Errorf("segments came as %v, want %v", got, want)
	}
}

func TestHLSLiveStart(t *testing.T) {
	segs := func(n int, d time.Duration) *mediaPlaylist {
		pl := &mediaPlaylist{target: 6 * time.Second}
		for i := 0; i < n; i++ {
			pl.segments = append(pl.segments, hlsSegment{uri: fmt.Sprint(i), dur: d})
		}
		return pl
	}
	for _, c := range []struct {
		n    int
		dur  time.Duration
		want int
	}{
		{20, time.Second, 8},     // 12 short segments
		{10, 6 * time.Second, 7}, // three, though 12 s would be two
		{3, 2 * time.Second, 0},  // the whole playlist, as it does not reach back further
		{10, 0, 7},               // no durations given: the target counts
	} {
		if got := segs(c.n, c.dur).liveStart(); got != c.want {
			t.Errorf("%d segments of %s: start at %d, want %d", c.n, c.dur, got, c.want)
		}
	}
}

// A server that is slow with its segments, and whose target duration is longer than its
// segments: the proxy must reload at the segments' pace, counted from the last reload, or it
// falls further behind the live edge than the playlist reaches back
func TestHLSKeepsUpWithSlowSegments(t *testing.T) {
	start := time.Now()
	published := func() int { return 3 + int(time.Since(start)/time.Second) } // a new 1 s segment every second
	media := func(int, int) string {
		last := published()
		s := fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", last-2)
		for i := last - 2; i <= last; i++ {
			s += fmt.Sprintf("#EXTINF:1.0,\nseg%d.aac\n", i)
		}
		return s
	}
	station := hlsStation(t, media, func(i int) []byte {
		time.Sleep(600 * time.Millisecond) // each segment takes a while
		return adts(2, byte(i))
	})
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/radio/media.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// read for 12 s; each segment must arrive within 3 s of its publication
	worst := time.Duration(0)
	for time.Since(start) < 12*time.Second {
		mark := readFrames(t, resp.Body, 2)[0]
		late := time.Since(start) - time.Duration(int(mark)-3)*time.Second
		if int(mark) > 3 && late > worst {
			worst = late
		}
	}
	if worst > 3*time.Second {
		t.Errorf("a segment arrived %s after it was published", worst)
	}
}

// One server answers every playlist with a single segment, always numbered 0, under a new
// name each time
func TestHLSOneSegmentPlaylist(t *testing.T) {
	media := func(first, _ int) string {
		return fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1,\nseg%d.aac\n", first)
	}
	station := hlsStation(t, media, func(i int) []byte { return adts(2, byte(i)) })
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/radio/media.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := readFrames(t, resp.Body, 6)
	if want := []byte{1, 1, 2, 2, 3, 3}; !bytes.Equal(got, want) {
		t.Errorf("segments came as %v, want %v", got, want)
	}
}
