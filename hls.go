package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// HLS is a playlist of short files that the player fetches one after another. Small radios
// do this badly, so the proxy does it for them: it follows the playlist, takes the audio out
// of the segments and sends the client one continuous AAC or MP3 stream, as an ordinary
// station would.

const (
	maxPlaylist  = 1 << 20
	maxSegment   = 32 << 20
	hlsBehind    = 3                // a live stream is joined at least this many segments before its end,
	hlsLead      = 12 * time.Second // and at least this much audio before it, as far as the playlist goes back
	masterLevels = 3
)

// looksLikeHLS says whether the answer might be an HLS playlist, by its label
func looksLikeHLS(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "mpegurl") {
		return true
	}
	ext := strings.ToLower(path.Ext(resp.Request.URL.Path))
	return (ext == ".m3u8" || ext == ".m3u") && !strings.HasPrefix(ct, "audio/") && !strings.HasPrefix(ct, "video/")
}

// isHLS says the same by content: a plain list of station addresses is not HLS
func isHLS(text []byte) bool {
	t := bytes.TrimLeft(bytes.TrimPrefix(text, []byte("\xef\xbb\xbf")), " \t\r\n")
	return bytes.HasPrefix(t, []byte("#EXTM3U")) &&
		(bytes.Contains(t, []byte("#EXT-X-STREAM-INF")) || bytes.Contains(t, []byte("#EXT-X-TARGETDURATION")) ||
			bytes.Contains(t, []byte("#EXT-X-MEDIA-SEQUENCE")))
}

type hlsSegment struct {
	uri    string
	dur    time.Duration // from #EXTINF, 0 when not given
	title  string        // from the playlist, often empty
	mapURI string        // initialisation segment, for fragmented MP4
	keyURI string        // AES-128 key, empty for a clear segment
	iv     []byte        // nil: the sequence number
}

type mediaPlaylist struct {
	seq      uint64 // sequence number of the first segment
	target   time.Duration
	ended    bool // a finished recording, not a live stream
	segments []hlsSegment
	refusal  *refusal // set when this playlist cannot be folded
}

// attrs reads the attribute list of a tag: KEY=value,KEY="quoted, value"
func attrs(s string) map[string]string {
	m := map[string]string{}
	for len(s) > 0 {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(s[:eq])
		s = s[eq+1:]
		var val string
		if strings.HasPrefix(s, `"`) {
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				val, s = s[1:], ""
			} else {
				val, s = s[1:1+end], s[end+2:]
			}
			s = strings.TrimPrefix(s, ",")
		} else if c := strings.IndexByte(s, ','); c >= 0 {
			val, s = s[:c], s[c+1:]
		} else {
			val, s = s, ""
		}
		m[strings.ToUpper(key)] = val
	}
	return m
}

func lines(text []byte) []string {
	var out []string
	for _, l := range strings.Split(string(bytes.TrimPrefix(text, []byte("\xef\xbb\xbf"))), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// pickVariant chooses from a master playlist the address of the media playlist to play:
// the best audio-only one, else a separate audio track, else the smallest of the rest
// (its audio is taken out of the video stream).
func pickVariant(text []byte) string {
	var audioOnly, audioTrack, smallest string
	var audioBW, smallBW int
	ls := lines(text)
	for i, l := range ls {
		switch {
		case strings.HasPrefix(l, "#EXT-X-MEDIA:"):
			a := attrs(l[len("#EXT-X-MEDIA:"):])
			if a["TYPE"] == "AUDIO" && a["URI"] != "" && (audioTrack == "" || a["DEFAULT"] == "YES") {
				audioTrack = a["URI"]
			}
		case strings.HasPrefix(l, "#EXT-X-STREAM-INF:"):
			a := attrs(l[len("#EXT-X-STREAM-INF:"):])
			uri := ""
			for _, n := range ls[i+1:] {
				if !strings.HasPrefix(n, "#") {
					uri = n
					break
				}
			}
			if uri == "" {
				continue
			}
			bw, _ := strconv.Atoi(a["BANDWIDTH"])
			codecs := strings.ToLower(a["CODECS"])
			video := a["RESOLUTION"] != "" || strings.Contains(codecs, "avc") || strings.Contains(codecs, "hvc") || strings.Contains(codecs, "hev")
			if !video && (audioOnly == "" || bw > audioBW) {
				audioOnly, audioBW = uri, bw
			}
			if smallest == "" || bw < smallBW {
				smallest, smallBW = uri, bw
			}
		}
	}
	switch {
	case audioOnly != "":
		return audioOnly
	case audioTrack != "":
		return audioTrack
	}
	return smallest
}

func parseMedia(text []byte) *mediaPlaylist {
	pl := &mediaPlaylist{target: 6 * time.Second}
	var keyURI, title, mapURI string
	var dur time.Duration
	var iv []byte
	for _, l := range lines(text) {
		switch {
		case strings.HasPrefix(l, "#EXT-X-MEDIA-SEQUENCE:"):
			pl.seq, _ = strconv.ParseUint(strings.TrimSpace(l[len("#EXT-X-MEDIA-SEQUENCE:"):]), 10, 64)
		case strings.HasPrefix(l, "#EXT-X-TARGETDURATION:"):
			if s, err := strconv.ParseFloat(strings.TrimSpace(l[len("#EXT-X-TARGETDURATION:"):]), 64); err == nil && s > 0 {
				pl.target = time.Duration(s * float64(time.Second))
			}
		case strings.HasPrefix(l, "#EXT-X-ENDLIST"):
			pl.ended = true
		case strings.HasPrefix(l, "#EXT-X-MAP:"):
			a := attrs(l[len("#EXT-X-MAP:"):])
			if mapURI = a["URI"]; a["BYTERANGE"] != "" {
				pl.refusal = refuse(http.StatusNotImplemented, "HLS with byte-range segments")
			}
		case strings.HasPrefix(l, "#EXT-X-BYTERANGE:"):
			pl.refusal = refuse(http.StatusNotImplemented, "HLS with byte-range segments")
		case strings.HasPrefix(l, "#EXT-X-KEY:"):
			a := attrs(l[len("#EXT-X-KEY:"):])
			switch a["METHOD"] {
			case "NONE", "":
				keyURI, iv = "", nil
			case "AES-128":
				keyURI, iv = a["URI"], nil
				if v := strings.TrimPrefix(strings.TrimPrefix(a["IV"], "0x"), "0X"); v != "" {
					iv, _ = hex.DecodeString(v)
				}
			default:
				pl.refusal = refuse(http.StatusPaymentRequired, "encrypted stream (%s)", a["METHOD"])
			}
		case strings.HasPrefix(l, "#EXTINF:"):
			title, dur = "", 0
			d := l[len("#EXTINF:"):]
			if c := strings.IndexByte(d, ','); c >= 0 {
				title = extinfTitle(d[c+1:])
				d = d[:c]
			}
			if s, err := strconv.ParseFloat(strings.TrimSpace(d), 64); err == nil && s > 0 {
				dur = time.Duration(s * float64(time.Second))
			}
		case !strings.HasPrefix(l, "#"):
			pl.segments = append(pl.segments, hlsSegment{uri: l, dur: dur, title: title, mapURI: mapURI, keyURI: keyURI, iv: iv})
			title, dur = "", 0
		}
	}
	if len(pl.segments) == 0 && pl.refusal == nil {
		pl.refusal = refuse(http.StatusBadGateway, "HLS playlist without segments")
	}
	return pl
}

// gunzip unpacks a playlist that the server compressed without being asked to
func gunzip(b []byte) []byte {
	if len(b) < 2 || b[0] != 0x1f || b[1] != 0x8b {
		return b
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return b
	}
	out, err := io.ReadAll(io.LimitReader(zr, maxPlaylist))
	if err != nil && len(out) == 0 {
		return b
	}
	return out
}

// stripID3 removes the tags around a segment of bare audio: ID3v2 in front (HLS puts a
// timestamp there, some stations the song), ID3v1 behind.
func stripID3(b []byte) []byte {
	if n := len(b); n >= 128 && string(b[n-128:n-125]) == "TAG" {
		b = b[:n-128]
	}
	for n := id3Size(b); n > 0; n = id3Size(b) {
		if n > len(b) {
			return nil
		}
		b = b[n:]
	}
	return b
}

// audioKind tells bare AAC (ADTS) from MP3 by the frame header
func audioKind(b []byte) string {
	if len(b) < 2 || b[0] != 0xff {
		return ""
	}
	switch {
	case b[1]&0xf6 == 0xf0:
		return "aac"
	case b[1]&0xe0 == 0xe0 && b[1]&0x06 != 0:
		return "mp3"
	}
	return ""
}

// hlsSession plays one HLS stream for one client
type hlsSession struct {
	p      *proxy
	ctx    context.Context
	header http.Header // what the client sent, for the requests made in its name

	media   *url.URL // the media playlist
	pl      *mediaPlaylist
	next    uint64    // sequence number of the next segment to send
	last    string    // name of the last segment sent (segName), to find our place in the next playlist
	loaded  time.Time // when the playlist now in pl was asked for
	seenSeq uint64    // sequence number the last playlist started with
	demux   *tsDemux
	codec   string // aac or mp3
	keys    map[string][]byte
	tracks  map[string]*mp4Track // by the address of the initialisation segment
	first   []byte               // audio of the first segment, fetched to learn the codec

	firstTitle string
}

// icyMetaint is how many bytes of audio lie between two metadata blocks
const icyMetaint = 16000

func (h *hlsSession) contentType() string {
	if h.codec == "mp3" {
		return "audio/mpeg"
	}
	return "audio/aac"
}

// get fetches an address in the client's name, following redirects
func (h *hlsSession) get(u *url.URL, limit int64) ([]byte, *url.URL, error) {
	ctx, cancel := context.WithTimeout(h.ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	for _, k := range []string{"User-Agent", "Authorization", "Cookie"} {
		if v := h.header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	if h.p.cfg.userAgent != "" {
		req.Header.Set("User-Agent", h.p.cfg.userAgent)
	}
	resp, err := h.p.follow.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, refuse(http.StatusBadGateway, "the station answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return b, resp.Request.URL, err
}

// audio fetches a segment and returns the audio in it, and the title of what plays in it
// when the station says: in ID3 tags, else in the playlist.
func (h *hlsSession) audio(seg hlsSegment, seq uint64) ([]byte, string, error) {
	u, err := h.media.Parse(seg.uri)
	if err != nil {
		return nil, "", err
	}
	b, _, err := h.get(u, maxSegment)
	if err != nil {
		return nil, "", err
	}
	if seg.keyURI != "" {
		if b, err = h.decrypt(b, seg, seq); err != nil {
			return nil, "", err
		}
	}
	title := seg.title
	if isTS(b) {
		if h.demux == nil {
			h.demux = newTSDemux()
		}
		out := h.demux.feed(b)
		if h.demux.title != "" {
			title = h.demux.title
		}
		return out, title, nil
	}
	if isMP4(b) {
		track, err := h.mp4Track(seg.mapURI)
		if err != nil {
			return nil, "", err
		}
		out, t, err := track.frames(b)
		if t != "" {
			title = t
		}
		return out, title, err
	}
	if t := id3Title(b); t != "" {
		title = t
	}
	return stripID3(b), title, nil
}

// mp4Track gives the audio track described by an initialisation segment
func (h *hlsSession) mp4Track(uri string) (*mp4Track, error) {
	if uri == "" {
		return nil, refuse(http.StatusBadGateway, "fragmented MP4 without an initialisation segment")
	}
	if t := h.tracks[uri]; t != nil {
		return t, nil
	}
	u, err := h.media.Parse(uri)
	if err != nil {
		return nil, err
	}
	b, _, err := h.get(u, 1<<20)
	if err != nil {
		return nil, err
	}
	t, err := parseMP4Init(b)
	if err != nil {
		return nil, err
	}
	if h.tracks == nil {
		h.tracks = map[string]*mp4Track{}
	}
	h.tracks[uri] = t
	return t, nil
}

func (h *hlsSession) decrypt(b []byte, seg hlsSegment, seq uint64) ([]byte, error) {
	key := h.keys[seg.keyURI]
	if key == nil {
		u, err := h.media.Parse(seg.keyURI)
		if err != nil {
			return nil, err
		}
		if key, _, err = h.get(u, 64); err != nil {
			return nil, err
		}
		if len(key) != 16 {
			return nil, errors.New("the segment key is not 16 bytes")
		}
		if h.keys == nil {
			h.keys = map[string][]byte{}
		}
		h.keys[seg.keyURI] = key
	}
	iv := seg.iv
	if len(iv) != 16 {
		iv = make([]byte, 16)
		binary.BigEndian.PutUint64(iv[8:], seq)
	}
	if len(b) == 0 || len(b)%aes.BlockSize != 0 {
		return nil, errors.New("an encrypted segment of an odd length")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(b, b)
	pad := int(b[len(b)-1])
	if pad < 1 || pad > aes.BlockSize {
		return nil, errors.New("wrong padding after decryption (wrong key?)")
	}
	return b[:len(b)-pad], nil
}

// load fetches the media playlist again
func (h *hlsSession) load() error {
	h.loaded = time.Now()
	text, _, err := h.get(h.media, maxPlaylist)
	if err != nil {
		return err
	}
	pl := parseMedia(gunzip(text))
	if pl.refusal != nil {
		return pl.refusal
	}
	h.pl = pl
	return nil
}

// openHLS prepares to play the playlist that was the answer of base. It returns nil and the
// reason when the stream is not one the proxy can fold; the playlist then goes to the
// client as it is.
func (p *proxy) openHLS(ctx context.Context, header http.Header, base *url.URL, text []byte) (*hlsSession, *refusal) {
	h := &hlsSession{p: p, ctx: ctx, header: header, media: base, loaded: time.Now()}
	for level := 0; bytes.Contains(text, []byte("#EXT-X-STREAM-INF")); level++ {
		uri := pickVariant(text)
		if uri == "" || level == masterLevels {
			return nil, refuse(http.StatusUnsupportedMediaType, "no usable variant in the master playlist")
		}
		u, err := h.media.Parse(uri)
		if err != nil {
			return nil, refusalFor("variant playlist:", err)
		}
		var final *url.URL
		h.loaded = time.Now()
		if text, final, err = h.get(u, maxPlaylist); err != nil {
			return nil, refusalFor("variant playlist:", err)
		}
		text, h.media = gunzip(text), final
	}
	h.pl = parseMedia(text)
	if h.pl.refusal != nil {
		return nil, h.pl.refusal
	}
	at := 0
	if !h.pl.ended {
		at = h.pl.liveStart()
	}
	h.next = h.pl.seq + uint64(at)
	first, title, err := h.audio(h.pl.segments[at], h.next)
	if err != nil {
		return nil, refusalFor("segment:", err)
	}
	if h.demux != nil {
		h.codec = h.demux.codec
	} else {
		h.codec = audioKind(first)
	}
	if h.codec == "" {
		return nil, refuse(http.StatusUnsupportedMediaType, "no AAC or MP3 audio in the segments")
	}
	h.first, h.firstTitle = first, title
	h.next++
	h.last = segName(h.pl.segments[at].uri)
	h.seenSeq = h.pl.seq
	return h, nil
}

// run plays the stream into out, segment by segment with the title of each ("" when the
// station names none), until the stream ends or the session's context does. It returns why.
func (h *hlsSession) run(out func(audio []byte, title string)) string {
	idle := h.p.cfg.idle
	out(h.first, h.firstTitle)
	h.first = nil
	lastNew := time.Now()
	for {
		pl := h.pl
		sent := false
		for at := h.position(pl); at < len(pl.segments); at++ {
			seg := pl.segments[at]
			h.next = pl.seq + uint64(at)
			b, title, err := h.audio(seg, h.next)
			if err != nil && h.ctx.Err() == nil {
				b, title, err = h.audio(seg, h.next) // once more, then go on without it
			}
			if h.ctx.Err() != nil {
				return "nobody listening"
			}
			if err != nil && h.demux != nil {
				h.demux.synced = false // what follows the hole starts in the middle of a frame
			}
			if err == nil {
				out(b, title)
			}
			h.next++
			h.last = segName(seg.uri)
			sent = true
		}
		h.seenSeq = pl.seq
		if sent {
			lastNew = time.Now()
		}
		if pl.ended {
			return "done"
		}
		if time.Since(lastNew) > 2*idle {
			return "no new segments from upstream"
		}
		// The playlist is asked for again a segment's length after it was last asked for, not
		// after the segments were fetched: on a slow server those fetches take a good part of
		// that time, and waiting a whole segment after them falls behind a little each round.
		// A playlist that did not change is asked for again after half of that.
		every := pl.target
		if n := len(pl.segments); n > 0 && pl.segments[n-1].dur > 0 && pl.segments[n-1].dur < every {
			every = pl.segments[n-1].dur
		}
		if !sent {
			every /= 2
		}
		wait := max(every, time.Second) - time.Since(h.loaded)
		select {
		case <-h.ctx.Done():
			return "nobody listening"
		case <-time.After(max(wait, 0)):
		}
		h.load() // on failure the old playlist stays and the next round tries again
	}
}

// liveStart gives the index where a client starts in a live playlist: far enough before
// its end that the client has some seconds of audio in hand (hlsLead, and hlsBehind
// segments at least), as far as the playlist reaches back.
func (pl *mediaPlaylist) liveStart() int {
	at, lead := len(pl.segments), time.Duration(0)
	for at > 0 && (lead < hlsLead || len(pl.segments)-at < hlsBehind) {
		at--
		d := pl.segments[at].dur
		if d <= 0 {
			d = pl.target
		}
		lead += d
	}
	return at
}

// segName is what names a segment from one playlist to the next: its address without the
// query, which some servers change on every reload (a session id in each segment address).
func segName(uri string) string {
	if i := strings.IndexByte(uri, '?'); i >= 0 {
		return uri[:i]
	}
	return uri
}

// position gives the index in pl of the next segment to send. The segment after the last
// one sent is found by its name where the names tell segments apart: some servers number
// every playlist from 1 again (each reload opens a new session), so the sequence number
// alone would say nothing new ever comes. Otherwise, or when that segment has left the
// window, the sequence number decides; one out of the window starts again near the end.
func (h *hlsSession) position(pl *mediaPlaylist) int {
	if h.last != "" {
		seen := make(map[string]bool, len(pl.segments))
		found, unique := -1, true
		for i, s := range pl.segments {
			name := segName(s.uri)
			if seen[name] {
				unique = false
				break
			}
			seen[name] = true
			if name == h.last {
				found = i
			}
		}
		if unique && found >= 0 {
			return found + 1
		}
		// Our last segment has left the playlist. With sequence numbers that do not move
		// (one server answers every playlist with a single new segment, numbered 0) all of
		// it came after that segment.
		if unique && pl.seq <= h.seenSeq {
			return 0
		}
	}
	end := pl.seq + uint64(len(pl.segments))
	if h.next < pl.seq || h.next > end {
		// we fell out of the window, or the station started its numbering again
		return pl.liveStart()
	}
	return int(h.next - pl.seq)
}
