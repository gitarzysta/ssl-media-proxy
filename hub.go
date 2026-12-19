package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// A hub is one connection to a station, shared by every client that plays it. It reads the
// station's stream once, without the metadata blocks, and each client gets the audio with
// metadata blocks of its own, so a client can join at any moment. A new client is first
// sent the last seconds from the hub's memory, which fills its buffer at once.
type hub struct {
	p        *proxy
	ctx      context.Context // ends with the connection to the station
	cancel   context.CancelFunc
	key      string      // what clients must ask for to share it; "" for a hub of one client
	header   http.Header // the station's answer headers, as clients get them
	metaint  int         // audio bytes between metadata blocks, 0 when the station has no metadata
	codec    string      // mp3 or aac
	upstream string      // where the station was reached

	mu          sync.Mutex
	recent      []piece // the last audio, for clients that join
	recentBytes int
	meta        string // the metadata text now in force: StreamTitle='…';
	subs        map[*sub]bool
	ended       bool
	reason      string
	linger      *time.Timer
}

// piece is audio as it came in
type piece struct {
	at time.Time
	b  []byte
}

// sub is one client's place in a hub
type sub struct {
	ch     chan item
	reason string // why the hub let go of this client alone
}

// item is a piece of audio, or a change of the metadata text
type item struct {
	audio  []byte
	meta   string
	isMeta bool
}

const subQueue = 256 // items a client may fall behind before it is dropped

// shareKey says under which name a request can share a station, "" when it cannot: only a
// plain request for the whole stream.
func (p *proxy) shareKey(r *http.Request, target string) string {
	if r.Method != http.MethodGet {
		return ""
	}
	if rng := strings.ReplaceAll(r.Header.Get("Range"), " ", ""); rng != "" && rng != "bytes=0-" {
		return ""
	}
	if r.Header.Get("Icy-MetaData") == "1" {
		return target + " icy"
	}
	return target
}

// joinHub gives a place in the hub that plays key, if there is one
func (p *proxy) joinHub(key string) (*hub, *sub) {
	if key == "" || !p.cfg.share {
		return nil, nil
	}
	p.mu.Lock()
	h := p.hubs[key]
	p.mu.Unlock()
	if h == nil {
		return nil, nil
	}
	if s := h.join(); s != nil {
		return h, s
	}
	return nil, nil
}

// newHub makes a hub and, when it has a key and sharing is on, lists it for others to join
func (p *proxy) newHub(ctx context.Context, cancel context.CancelFunc, key string) *hub {
	h := &hub{p: p, ctx: ctx, cancel: cancel, subs: map[*sub]bool{}}
	if key != "" && p.cfg.share {
		p.mu.Lock()
		if p.hubs[key] == nil { // two clients may have started the same station at once
			p.hubs[key] = h
			h.key = key
		}
		p.mu.Unlock()
	}
	return h
}

func (h *hub) join() *sub {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ended {
		return nil
	}
	if h.linger != nil {
		h.linger.Stop()
		h.linger = nil
	}
	s := &sub{ch: make(chan item, subQueue)}
	if h.meta != "" {
		s.ch <- item{meta: h.meta, isMeta: true}
	}
	if len(h.recent) > 0 {
		var all []byte
		for _, pc := range h.recent {
			all = append(all, pc.b...)
		}
		// from a frame boundary, so the client's decoder starts cleanly
		s.ch <- item{audio: all[frameStart(all, h.codec):]}
	}
	h.subs[s] = true
	return s
}

// leave is called by a client that is done. The last one out stops the station connection:
// at once for a hub of its own, after a while for a shared one, in case it comes back.
func (h *hub) leave(s *sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, s)
	if len(h.subs) > 0 || h.ended {
		return
	}
	if h.key == "" || h.p.cfg.linger <= 0 {
		h.cancel()
		return
	}
	h.linger = time.AfterFunc(h.p.cfg.linger, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.subs) == 0 {
			h.cancel()
		}
	})
}

func (h *hub) listeners() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// send gives an item to every client. In a shared hub a client whose queue is full is
// dropped, so that one slow radio does not hold up the others; a hub of one client waits
// for it instead, as a plain connection would.
func (h *hub) send(it item) {
	h.mu.Lock()
	if h.key == "" {
		subs := make([]*sub, 0, 1)
		for s := range h.subs {
			subs = append(subs, s)
		}
		h.mu.Unlock()
		for _, s := range subs {
			select {
			case s.ch <- it:
			case <-h.ctx.Done():
			}
		}
		return
	}
	for s := range h.subs {
		select {
		case s.ch <- it:
		default:
			s.reason = "client too slow for the shared stream"
			close(s.ch)
			delete(h.subs, s)
		}
	}
	h.mu.Unlock()
}

// audio passes on a piece of the stream. The hub keeps b.
func (h *hub) audio(b []byte) {
	if len(b) == 0 {
		return
	}
	// A client that joins first gets what came in over the last seconds (burstTime), and at
	// least burst bytes: as much audio in hand as a client that started the stream. A fixed
	// amount would not do, as some sources deliver in lumps seconds apart (HLS segments,
	// servers that send 16 KB at a time).
	if h.key != "" && (h.p.cfg.burst > 0 || h.p.cfg.burstTime > 0) {
		now := time.Now()
		h.mu.Lock()
		h.recent = append(h.recent, piece{now, b})
		h.recentBytes += len(b)
		for len(h.recent) > 1 && now.Sub(h.recent[0].at) > h.p.cfg.burstTime &&
			h.recentBytes-len(h.recent[0].b) >= h.p.cfg.burst {
			h.recentBytes -= len(h.recent[0].b)
			h.recent[0] = piece{}
			h.recent = h.recent[1:]
		}
		h.mu.Unlock()
	}
	h.send(item{audio: b})
}

// setMeta announces a new metadata text, if it is new
func (h *hub) setMeta(text string) {
	h.mu.Lock()
	same := text == "" || text == h.meta
	if !same {
		h.meta = text
	}
	h.mu.Unlock()
	if !same {
		h.send(item{meta: text, isMeta: true})
	}
}

// finish ends the hub: the station is gone, or nobody listens any more
func (h *hub) finish(reason string) {
	h.cancel()
	h.mu.Lock()
	h.ended, h.reason = true, reason
	for s := range h.subs {
		close(s.ch)
	}
	h.subs = map[*sub]bool{}
	h.mu.Unlock()
	if h.key != "" {
		h.p.mu.Lock()
		if h.p.hubs[h.key] == h {
			delete(h.p.hubs, h.key)
		}
		h.p.mu.Unlock()
	}
}

// pump reads the station's stream until it ends, taking the metadata blocks out of it:
// after every metaint bytes of audio comes a length byte (in units of 16) and that much text.
func (h *hub) pump(body io.ReadCloser, metaint int) {
	defer body.Close()
	idle := time.AfterFunc(h.p.cfg.idle, h.cancel)
	defer idle.Stop()
	left := metaint // audio bytes before the next block
	var block []byte
	need := -1 // bytes of the block still to come; -1: not in a block
	for {
		buf := make([]byte, 16<<10)
		n, err := body.Read(buf)
		if n > 0 {
			idle.Reset(h.p.cfg.idle)
		}
		for b := buf[:n]; len(b) > 0; {
			switch {
			case metaint == 0:
				h.audio(b)
				b = nil
			case need < 0 && left > 0:
				k := min(left, len(b))
				h.audio(b[:k])
				b, left = b[k:], left-k
			case need < 0: // the length byte
				need, block = int(b[0])*16, block[:0]
				b = b[1:]
			default:
				k := min(need, len(b))
				block = append(block, b[:k]...)
				b, need = b[k:], need-k
			}
			if need == 0 {
				h.setMeta(strings.TrimRight(string(block), "\x00"))
				need, left = -1, metaint
			}
		}
		if err != nil {
			switch {
			case h.listeners() == 0 && h.ctx.Err() != nil:
				h.finish("nobody listening")
			case h.ctx.Err() != nil:
				h.finish("no data from upstream")
			case err == io.EOF:
				h.finish("upstream closed")
			default:
				h.finish("upstream: " + err.Error())
			}
			return
		}
	}
}

// pumpHLS plays an HLS session into the hub
func (h *hub) pumpHLS(s *hlsSession) {
	reason := s.run(func(audio []byte, title string) {
		if title != "" {
			h.setMeta(icyText(title))
		}
		h.audio(audio)
	})
	h.finish(reason)
}

// serveClient writes the stream to one client until either side ends. A client that asked
// for metadata gets a block after every metaint bytes: the text when it changed, else a zero.
func (h *hub) serveClient(conn net.Conn, st *stream, s *sub, icy bool, note string) {
	defer h.leave(s)
	idle := h.p.cfg.idle
	write := func(b []byte) bool {
		for len(b) > 0 {
			n := min(len(b), 16<<10)
			conn.SetWriteDeadline(time.Now().Add(idle))
			if _, err := conn.Write(b[:n]); err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					st.setEnd("client stopped reading")
				} else {
					st.setEnd("client closed")
				}
				return false
			}
			st.bytes.Add(int64(n))
			b = b[n:]
		}
		return true
	}
	icy = icy && h.metaint > 0
	left, pending := h.metaint, ""
	for it := range s.ch {
		if it.isMeta {
			pending = it.meta
			if title := streamTitle(it.meta); title != "" {
				st.setNote(strings.TrimPrefix(note+", playing: "+title, ", "))
			}
			continue
		}
		b := it.audio
		if !icy {
			if !write(b) {
				return
			}
			continue
		}
		for len(b) > 0 {
			n := min(len(b), left)
			if !write(b[:n]) {
				return
			}
			b, left = b[n:], left-n
			if left == 0 {
				block := []byte{0}
				if pending != "" {
					block, pending = icyBlock(pending), ""
				}
				if !write(block) {
					return
				}
				left = h.metaint
			}
		}
	}
	if s.reason != "" {
		st.setEnd(s.reason)
		return
	}
	h.mu.Lock()
	reason := h.reason
	h.mu.Unlock()
	st.setEnd(reason)
}

// answerFromHub takes over the client's connection, writes the answer headers and then
// the stream.
func (p *proxy) answerFromHub(w http.ResponseWriter, r *http.Request, st *stream, h *hub, s *sub, note string) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		h.leave(s)
		http.Error(w, "ssl-media-proxy: cannot take over the connection", http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		h.leave(s)
		st.setEnd("client: " + err.Error())
		return
	}
	defer conn.Close()
	icy := r.Header.Get("Icy-MetaData") == "1"
	st.setNote(note)

	var head strings.Builder
	head.WriteString("HTTP/1.1 200 OK\r\n")
	for k, vs := range h.header {
		for _, v := range vs {
			fmt.Fprintf(&head, "%s: %s\r\n", k, v)
		}
	}
	if icy && h.metaint > 0 {
		fmt.Fprintf(&head, "icy-metaint: %d\r\n", h.metaint)
	}
	fmt.Fprintf(&head, "X-Media-Proxy-Timing: %s\r\n", st.timing())
	if h.upstream != "" {
		fmt.Fprintf(&head, "X-Media-Proxy-Upstream: %s\r\n", h.upstream)
	}
	head.WriteString("Connection: close\r\n\r\n")
	conn.SetWriteDeadline(time.Now().Add(p.cfg.idle))
	if _, err := io.WriteString(conn, head.String()); err != nil {
		h.leave(s)
		st.setEnd("client closed")
		return
	}
	h.serveClient(conn, st, s, icy, note)
}

// streamCodec says whether a station's content type is one whose stream can be joined in
// the middle, and which
func streamCodec(contentType string) string {
	switch strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])) {
	case "audio/mpeg", "audio/mp3", "audio/mpeg3", "audio/x-mpeg":
		return "mp3"
	case "audio/aac", "audio/aacp", "audio/x-aac":
		return "aac"
	}
	return ""
}

// frameLen gives the length of the audio frame b starts with, 0 when it starts with none
func frameLen(b []byte, codec string) int {
	if len(b) < 6 || b[0] != 0xff {
		return 0
	}
	if codec == "aac" {
		if b[1]&0xf6 != 0xf0 {
			return 0
		}
		if n := int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5])>>5; n >= 7 {
			return n
		}
		return 0
	}
	version, layer := b[1]>>3&3, b[1]>>1&3 // 3 = MPEG-1, 2 = MPEG-2, 0 = MPEG-2.5; layer 3 = I, 2 = II, 1 = III
	rate, freq, pad := int(b[2]>>4), int(b[2]>>2&3), int(b[2]>>1&1)
	if b[1]&0xe0 != 0xe0 || version == 1 || layer == 0 || rate == 0 || rate == 15 || freq == 3 {
		return 0
	}
	var kbps []int
	switch {
	case version == 3 && layer == 3:
		kbps = []int{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448}
	case version == 3 && layer == 2:
		kbps = []int{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384}
	case version == 3:
		kbps = []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	case layer == 3:
		kbps = []int{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256}
	default:
		kbps = []int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
	}
	hz := []int{44100, 48000, 32000}[freq]
	switch version {
	case 2:
		hz /= 2
	case 0:
		hz /= 4
	}
	bps := kbps[rate] * 1000
	switch {
	case layer == 3:
		return (12*bps/hz + pad) * 4
	case layer == 1 && version != 3:
		return 72*bps/hz + pad
	}
	return 144*bps/hz + pad
}

// frameStart finds the first place in b where a frame begins and another follows it
func frameStart(b []byte, codec string) int {
	for i := 0; i+8 < len(b); i++ {
		n := frameLen(b[i:], codec)
		if n > 0 && i+n+6 <= len(b) && frameLen(b[i+n:], codec) > 0 {
			return i
		}
	}
	return 0
}
