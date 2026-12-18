package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	dialTimeout   = 10 * time.Second
	headerTimeout = 15 * time.Second
)

type proxy struct {
	cfg      config
	names    map[string]bool // what this machine is called
	client   *http.Client    // passes redirects on to the radio
	follow   *http.Client    // follows them: for what the proxy fetches itself (HLS)
	limits   limits
	tunnels  atomic.Int64                                                      // CONNECT requests served
	dial     func(ctx context.Context, network, addr string) (net.Conn, error) // to a station, by the proxy's rules
	refusals refusals
	started  time.Time

	mu     sync.Mutex
	nextID uint64
	active map[uint64]*stream
	recent []*stream       // finished, newest last
	hubs   map[string]*hub // stations being played that more clients can join
}

type ctxKey int

const streamKey ctxKey = 0

func newProxy(cfg config) *proxy {
	p := &proxy{cfg: cfg, refusals: refusals{keep: cfg.remember}, limits: limits{perClient: cfg.perClient, total: cfg.maxStreams, perMinute: cfg.perMinute}, started: time.Now(), active: map[uint64]*stream{}, names: map[string]bool{}, hubs: map[string]*hub{}}
	if name, err := os.Hostname(); err == nil {
		name = strings.ToLower(name)
		short := strings.SplitN(name, ".", 2)[0]
		for _, n := range []string{name, short, short + ".local", short + ".lan", short + ".home"} {
			p.names[n] = true
		}
	}

	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 15 * time.Second}
	if !cfg.privateTargets {
		// Checked on the resolved address, so a public name pointing at the LAN is refused too
		dialer.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, _ := net.SplitHostPort(address)
			if ip := net.ParseIP(host); ip == nil || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
				return fmt.Errorf("target address %s is not public", host)
			}
			return nil
		}
	}
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !cfg.upstream6 {
			network = "tcp4"
		}
		return dialer.DialContext(ctx, network, addr)
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !cfg.upstream6 {
			network = "tcp4"
		}
		return dialer.DialContext(ctx, network, addr)
	}
	tlsCfg := &tls.Config{
		ClientSessionCache: tls.NewLRUClientSessionCache(512),
		NextProtos:         []string{"http/1.1"},
		// Old streaming servers are still out there, and the radios themselves accept them:
		// TLS 1.0 and the key exchanges Go no longer offers by default. Certificates are
		// checked all the same.
		MinVersion:   tls.VersionTLS10,
		CipherSuites: oldAndNewCipherSuites(),
	}

	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &icyConn{Conn: c}, nil
		},
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			host, _, _ := net.SplitHostPort(addr)
			cfg := tlsCfg.Clone()
			cfg.ServerName = host
			tc := tls.Client(c, cfg)
			hctx, cancel := context.WithTimeout(ctx, dialTimeout)
			defer cancel()
			start := time.Now()
			if err := tc.HandshakeContext(hctx); err != nil {
				c.Close()
				return nil, err
			}
			if st, _ := ctx.Value(streamKey).(*stream); st != nil {
				st.addTLS(time.Since(start), tc.ConnectionState().DidResume)
			}
			return &icyConn{Conn: tc}, nil
		},
		DisableCompression:    true, // audio does not compress, and the radio could not unpack it
		ResponseHeaderTimeout: headerTimeout,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
	}
	p.client = &http.Client{
		Transport: tr,
		// Redirects go back to the client: its next request comes through here as well
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	p.follow = &http.Client{Transport: tr}
	return p
}

// oldAndNewCipherSuites lists what Go offers by default and, after it, the suites it has
// retired that still do encrypt (so not RC4)
func oldAndNewCipherSuites() []uint16 {
	var ids []uint16
	for _, s := range tls.CipherSuites() {
		ids = append(ids, s.ID)
	}
	for _, s := range tls.InsecureCipherSuites() {
		if !strings.Contains(s.Name, "RC4") {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func (p *proxy) allowed(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if len(p.cfg.clients) == 0 {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	for _, n := range p.cfg.clients {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// handler is the proxy on one port: scheme says how that port talks to the stations when
// the request does not say (X-Forwarded-Proto)
type handler struct {
	p      *proxy
	scheme string
}

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := h.p
	if !p.allowed(r.RemoteAddr) {
		http.Error(w, "this client may not use the proxy", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	if r.Host == "" {
		http.Error(w, "no station: give the whole address in the request line, or a Host header", http.StatusBadRequest)
		return
	}
	if p.self(r) { // asked for by our own name and port: the status pages
		switch r.URL.Path {
		case "/", "/status":
			p.statusPage(w, r)
		case "/status.json":
			p.statusJSON(w, r)
		case "/healthz":
			io.WriteString(w, "ok\n")
		default:
			http.NotFound(w, r)
		}
		return
	}
	// How to reach the station, in the order of what says so: the whole address in the
	// request line, as clients write to any HTTP proxy (here https:// is allowed too); a
	// header; the port the request came to.
	forwarded := strings.ToLower(r.Header.Get("X-Forwarded-Proto"))
	r.Header.Del("X-Forwarded-Proto") // ours, not the station's
	if r.URL.IsAbs() {
		if r.URL.Scheme != "http" && r.URL.Scheme != "https" || r.URL.Hostname() == "" {
			http.Error(w, "only http:// and https:// addresses", http.StatusBadRequest)
			return
		}
		target := *r.URL
		p.limited(w, r, &target)
		return
	}
	scheme := h.scheme
	if forwarded == "https" || forwarded == "http" {
		scheme = forwarded
	}
	target, err := url.Parse(scheme + "://" + r.Host + r.RequestURI)
	if err != nil || target.Hostname() == "" {
		http.Error(w, "the Host header and path do not make an address", http.StatusBadRequest)
		return
	}
	p.limited(w, r, target)
}

// limited serves the request unless the client, or the proxy as a whole, has enough going
func (p *proxy) limited(w http.ResponseWriter, r *http.Request, target *url.URL) {
	leave, status, why := p.limits.enter(r.RemoteAddr)
	if leave == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "ssl-media-proxy: "+why, status)
		return
	}
	defer leave()
	p.serve(w, r, target)
}

// self says whether a request is for the proxy's own pages rather than for a station: it
// is written as to a web server (a path, not a whole address) and its Host names this
// machine. Behind Docker's port mapping the proxy cannot know its outside name or port, so
// unless it was told to fetch from private addresses too, every private address and local
// name counts as this machine: none of them could be a station anyway.
func (p *proxy) self(r *http.Request) bool {
	if r.URL.IsAbs() {
		return false
	}
	host, port := r.Host, ""
	if h, pt, err := net.SplitHostPort(r.Host); err == nil {
		host, port = h, pt
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	ip := net.ParseIP(host)
	if !p.cfg.privateTargets {
		if ip != nil {
			return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
		}
		for _, end := range []string{".local", ".lan", ".home", ".internal", ".localdomain"} {
			if strings.HasSuffix(host, end) {
				return true
			}
		}
		return !strings.Contains(host, ".") || p.names[host]
	}
	// A station may be on another port of this very machine: only our own port is us
	la, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if la == nil || port != strconv.Itoa(la.Port) {
		return false
	}
	if host == "localhost" || p.names[host] {
		return true
	}
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

var hopHeaders = map[string]bool{
	"Connection": true, "Proxy-Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// Dropped from the answer: the first is written by us, the others tell a browser to come back
// over TLS or HTTP/3, which is exactly what the client is avoiding.
var dropFromAnswer = map[string]bool{
	"Content-Length": true, "Alt-Svc": true, "Strict-Transport-Security": true,
}

func (p *proxy) serve(w http.ResponseWriter, r *http.Request, target *url.URL) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "GET and HEAD only", http.StatusMethodNotAllowed)
		return
	}
	st := p.begin(r, target)
	defer p.end(st)

	// What was refused a moment ago is refused again without asking the station
	memo := r.Method + " " + target.String()
	if ref := p.refusals.get(memo); ref != nil {
		p.refuse(w, st, memo, ref, true)
		return
	}

	// Somebody may be playing this station already
	key := p.shareKey(r, target.String())
	if h, s := p.joinHub(key); h != nil {
		st.joined(h)
		p.answerFromHub(w, r, st, h, s, "joined a stream already playing")
		return
	}

	// The connection to the station does not hang on this client's request: when it turns
	// out to be a stream that others can join, a hub takes it over and it lives on.
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), streamKey, st))
	var handedOver atomic.Bool
	defer context.AfterFunc(r.Context(), func() {
		if !handedOver.Load() {
			cancel()
		}
	})()
	defer func() {
		if !handedOver.Load() {
			cancel()
		}
	}()
	ctx = httptrace.WithClientTrace(ctx, st.trace())

	req, err := http.NewRequestWithContext(ctx, r.Method, target.String(), nil)
	if err != nil {
		st.setEnd("bad target: " + err.Error())
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for k, v := range r.Header {
		if hopHeaders[k] || k == "Accept-Encoding" {
			continue
		}
		if k == "Icy-Metadata" {
			k = "Icy-MetaData" // the spelling every player uses; some old servers compare it exactly
		}
		req.Header[k] = v
	}
	if p.cfg.userAgent != "" {
		req.Header.Set("User-Agent", p.cfg.userAgent)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			st.setEnd("client closed")
			return
		}
		p.refuse(w, st, memo, refusalFor("", err), false)
		return
	}
	// SHOUTcast servers show a page about the station to anything that calls itself a
	// browser, as radios often do, or send it on to that page, and give the stream to
	// players. Before calling it a web page, ask once more as a player.
	if r.Method == http.MethodGet && !p.cfg.passthrough && (isWebPage(resp) || toWebPage(resp)) && !strings.HasPrefix(req.Header.Get("User-Agent"), "VLC/") {
		again := req.Clone(ctx)
		again.Header.Set("User-Agent", "VLC/3.0.21 LibVLC/3.0.21")
		if resp2, err := p.client.Do(again); err == nil {
			if isWebPage(resp2) || toWebPage(resp2) {
				resp2.Body.Close()
			} else {
				resp.Body.Close()
				resp = resp2
				st.setNote("asked again as a player")
			}
		}
	}
	closeBody := true
	defer func() {
		if closeBody {
			resp.Body.Close()
		}
	}()
	defer st.readLink() // while the socket is still open
	st.gotAnswer(resp)

	var body io.Reader = resp.Body
	length := resp.ContentLength
	if p.cfg.foldHLS && r.Method == http.MethodGet && looksLikeHLS(resp) {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxPlaylist))
		if isHLS(gunzip(text)) {
			hls, why := p.openHLS(ctx, r.Header, resp.Request.URL, gunzip(text))
			if hls == nil && r.Context().Err() != nil {
				st.setEnd("client closed")
				return
			}
			if hls == nil && !p.cfg.passthrough {
				p.refuse(w, st, memo, why, false)
				return
			}
			if hls != nil {
				st.firstByte()
				if hls.pl.ended {
					key = "" // a recording: everyone hears it from its start
				}
				h := p.newHub(ctx, cancel, key)
				h.header = http.Header{"Content-Type": {hls.contentType()}, "Cache-Control": {"no-cache"}}
				h.metaint, h.codec, h.upstream = icyMetaint, hls.codec, st.upstreamAddr()
				s := h.join()
				handedOver.Store(true)
				go h.pumpHLS(hls)
				st.joined(h)
				p.answerFromHub(w, r, st, h, s, "HLS sent as "+hls.contentType())
				return
			}
			st.setNote("HLS passed on as it is: " + why.reason)
		}
		body, length = bytes.NewReader(text), int64(len(text))
		st.firstByte()
	} else if r.Method == http.MethodGet && length != 0 {
		if isWebPage(resp) && !p.cfg.passthrough {
			p.refuse(w, st, memo, refuse(http.StatusGone, "a web page, not a stream"), false)
			return
		}
		// Nothing can be passed on before the station's first byte anyway, so the answer
		// waits for it and can say how long it took.
		br := bufio.NewReaderSize(resp.Body, 32<<10)
		var timedOut atomic.Bool
		wait := time.AfterFunc(p.cfg.idle, func() {
			timedOut.Store(true)
			cancel()
		})
		_, err := br.Peek(1)
		wait.Stop()
		if err == nil {
			st.firstByte()
		}
		body = br
		if live := isLiveAudio(resp); live && !p.cfg.passthrough {
			if timedOut.Load() {
				p.refuse(w, st, memo, refuse(http.StatusGatewayTimeout, "no audio within %s", p.cfg.idle), false)
				return
			}
			// A stream that only trickles would keep the radio waiting for minutes
			if err == nil {
				enough := make(chan int, 1)
				go func() {
					b, _ := br.Peek(trickleBytes)
					enough <- len(b)
				}()
				select {
				case <-enough:
				case <-time.After(trickleWait):
					cancel()
					n := <-enough
					p.refuse(w, st, memo, refuse(http.StatusGatewayTimeout, "trickle: %d B/s", n/int(trickleWait/time.Second)), false)
					return
				case <-r.Context().Done():
					cancel()
					<-enough
					st.setEnd("client closed")
					return
				}
			}
		}

		// A live MP3 or AAC stream can be joined in the middle, so it goes through a hub
		if codec := streamCodec(resp.Header.Get("Content-Type")); err == nil && key != "" && p.cfg.share &&
			codec != "" && resp.StatusCode == http.StatusOK && length < 0 {
			h := p.newHub(ctx, cancel, key)
			h.header = http.Header{}
			for k, vs := range resp.Header {
				if !hopHeaders[k] && !dropFromAnswer[k] && k != "Icy-Metaint" {
					h.header[k] = vs
				}
			}
			h.metaint, _ = strconv.Atoi(strings.TrimSpace(resp.Header.Get("Icy-Metaint")))
			h.codec, h.upstream = codec, st.upstreamAddr()
			s := h.join()
			handedOver.Store(true)
			closeBody = false
			go h.pump(struct {
				io.Reader
				io.Closer
			}{br, resp.Body}, h.metaint)
			st.joined(h)
			p.answerFromHub(w, r, st, h, s, "")
			return
		}
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "ssl-media-proxy: cannot take over the connection", http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		st.setEnd("client: " + err.Error())
		return
	}
	defer conn.Close()

	// The answer is written by hand: no chunking, which a small client then need not undo,
	// and the end of the stream is the end of the connection.
	var head strings.Builder
	text := http.StatusText(resp.StatusCode)
	if text == "" {
		text = "Status"
	}
	fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\n", resp.StatusCode, text)
	for k, vs := range resp.Header {
		if hopHeaders[k] || dropFromAnswer[k] {
			continue
		}
		for _, v := range vs {
			fmt.Fprintf(&head, "%s: %s\r\n", k, v)
		}
	}
	if length >= 0 {
		fmt.Fprintf(&head, "Content-Length: %d\r\n", length)
	}
	fmt.Fprintf(&head, "X-Media-Proxy-Timing: %s\r\n", st.timing())
	if up := st.upstreamAddr(); up != "" {
		fmt.Fprintf(&head, "X-Media-Proxy-Upstream: %s\r\n", up)
	}
	head.WriteString("Connection: close\r\n\r\n")

	conn.SetWriteDeadline(time.Now().Add(p.cfg.idle))
	if _, err := io.WriteString(conn, head.String()); err != nil {
		st.setEnd("client closed")
		return
	}
	if r.Method == http.MethodHead {
		st.setEnd("done")
		return
	}
	// A stream that stops moving in either direction is given up: the watchdog cancels the
	// upstream request, the write deadline covers a client that no longer reads.
	idle := time.AfterFunc(p.cfg.idle, func() {
		st.setEnd("no data from upstream")
		cancel()
	})
	defer idle.Stop()
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			idle.Reset(p.cfg.idle)
			conn.SetWriteDeadline(time.Now().Add(p.cfg.idle))
			if _, werr := conn.Write(buf[:n]); werr != nil {
				var ne net.Error
				if errors.As(werr, &ne) && ne.Timeout() {
					st.setEnd("client stopped reading")
				} else {
					st.setEnd("client closed")
				}
				return
			}
			st.bytes.Add(int64(n))
		}
		if err != nil {
			if err == io.EOF {
				st.setEnd("upstream closed")
			} else {
				st.setEnd("upstream: " + err.Error())
			}
			return
		}
	}
}

// icyConn lets Go's HTTP client talk to SHOUTcast v1 servers, which answer "ICY 200 OK"
// instead of "HTTP/1.0 200 OK".
type icyConn struct {
	net.Conn
	checked bool
	pre     []byte
}

func (c *icyConn) Read(p []byte) (int, error) {
	if !c.checked {
		c.checked = true
		var b [4]byte
		n, err := io.ReadFull(c.Conn, b[:])
		if n == 4 && string(b[:]) == "ICY " {
			c.pre = []byte("HTTP/1.0 ")
		} else {
			c.pre = append([]byte(nil), b[:n]...)
		}
		if len(c.pre) == 0 {
			return 0, err
		}
	}
	if len(c.pre) > 0 {
		n := copy(p, c.pre)
		c.pre = c.pre[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

// tcpConn digs the TCP socket out of what the transport hands back
func tcpConn(c net.Conn) *net.TCPConn {
	for {
		switch v := c.(type) {
		case *net.TCPConn:
			return v
		case *icyConn:
			c = v.Conn
		case *tls.Conn:
			c = v.NetConn()
		default:
			return nil
		}
	}
}

// stream is one request of a client, with what was measured for it
type stream struct {
	id      uint64
	client  string
	target  string
	started time.Time

	bytes atomic.Int64

	mu       sync.Mutex
	status   int
	ctype    string
	location string // where a redirect answer points
	note     string // what the proxy did besides passing the stream on
	upstream string // address and port the station was reached at
	hub      *hub   // the shared connection this client listens through, if any
	joiner   bool   // it joined a stream that was already playing
	end      string
	ended    time.Time
	dns      time.Duration
	connect  time.Duration
	tls      time.Duration
	headers  time.Duration // request received to the station's answer headers
	ttfb     time.Duration // ... to its first byte of content; 0 when there was none
	resumed  bool
	reused   bool
	dnsStart time.Time
	conStart time.Time
	up       *net.TCPConn
	link     linkInfo // last reading of the upstream socket
}

func (s *stream) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { s.mu.Lock(); s.dnsStart = time.Now(); s.mu.Unlock() },
		DNSDone: func(httptrace.DNSDoneInfo) {
			s.mu.Lock()
			s.dns += time.Since(s.dnsStart)
			s.mu.Unlock()
		},
		ConnectStart: func(string, string) { s.mu.Lock(); s.conStart = time.Now(); s.mu.Unlock() },
		ConnectDone: func(_, _ string, err error) {
			s.mu.Lock()
			if err == nil {
				s.connect += time.Since(s.conStart)
			}
			s.mu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			s.mu.Lock()
			s.reused = info.Reused
			s.up = tcpConn(info.Conn)
			s.upstream = info.Conn.RemoteAddr().String()
			s.mu.Unlock()
		},
	}
}

func (s *stream) addTLS(d time.Duration, resumed bool) {
	s.mu.Lock()
	s.tls += d
	s.resumed = resumed
	s.mu.Unlock()
}

func (s *stream) gotAnswer(resp *http.Response) {
	s.mu.Lock()
	s.headers = time.Since(s.started)
	s.status = resp.StatusCode
	s.ctype = resp.Header.Get("Content-Type")
	s.location = resp.Header.Get("Location")
	s.mu.Unlock()
}

// joined notes that the client listens through h. One that did not start h itself has no
// timings of its own.
func (s *stream) joined(h *hub) {
	s.mu.Lock()
	s.hub = h
	if s.status == 0 {
		s.joiner = true
		s.status, s.ctype, s.upstream = http.StatusOK, h.header.Get("Content-Type"), h.upstream
		s.headers = time.Since(s.started)
		s.ttfb = s.headers
	}
	s.mu.Unlock()
}

// refused notes the status the proxy itself answered with
func (s *stream) refused(status int) {
	s.mu.Lock()
	s.status, s.ctype = status, ""
	s.mu.Unlock()
}

func (s *stream) firstByte() { s.mu.Lock(); s.ttfb = time.Since(s.started); s.mu.Unlock() }

func (s *stream) upstreamAddr() string { s.mu.Lock(); defer s.mu.Unlock(); return s.upstream }

func (s *stream) setNote(n string) { s.mu.Lock(); s.note = n; s.mu.Unlock() }

// setEnd keeps the first reason: later ones are consequences of it
func (s *stream) setEnd(why string) {
	s.mu.Lock()
	if s.end == "" {
		s.end = why
	}
	s.mu.Unlock()
}

func ms(d time.Duration) int64 { return d.Milliseconds() }

// timing is sent to the client in the X-Media-Proxy-Timing header and written to the log,
// in ms. dns, connect and tls are the parts of reaching the station; headers and ttfb are
// counted from the client's request.
func (s *stream) timing() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := fmt.Sprintf("dns=%d connect=%d tls=%d headers=%d", ms(s.dns), ms(s.connect), ms(s.tls), ms(s.headers))
	if s.ttfb > 0 {
		t += fmt.Sprintf(" ttfb=%d", ms(s.ttfb))
	}
	if s.resumed {
		t += " resumed"
	}
	if s.reused {
		t += " reused"
	}
	if s.joiner {
		t += " shared"
	}
	return t
}

func (p *proxy) begin(r *http.Request, target *url.URL) *stream {
	st := &stream{client: r.RemoteAddr, target: target.String(), started: time.Now()}
	p.mu.Lock()
	p.nextID++
	st.id = p.nextID
	p.active[st.id] = st
	p.mu.Unlock()
	return st
}

func (p *proxy) end(st *stream) {
	st.setEnd("done")
	st.mu.Lock()
	st.ended = time.Now()
	st.up = nil
	line := fmt.Sprintf("#%d %s %s", st.id, st.client, st.target)
	if st.upstream != "" {
		line += " at " + st.upstream
	}
	line += fmt.Sprintf(" -> %d %s", st.status, st.ctype)
	if st.location != "" {
		line += " to " + st.location
	}
	if st.note != "" {
		line += " (" + st.note + ")"
	}
	end, dur, link := st.end, st.ended.Sub(st.started), st.link
	st.mu.Unlock()
	log.Printf("%s [%s] %d B in %s, %s; %s", line, st.timing(), st.bytes.Load(), dur.Round(time.Millisecond), link, end)

	p.mu.Lock()
	delete(p.active, st.id)
	p.recent = append(p.recent, st)
	if len(p.recent) > 100 {
		p.recent = p.recent[len(p.recent)-100:]
	}
	p.mu.Unlock()
}
