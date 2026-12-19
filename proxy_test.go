package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// testProxy starts one port of the proxy, passing on over the given scheme
func testProxy(t *testing.T, scheme string) (*proxy, *httptest.Server) {
	p := newProxy(config{idle: 2 * time.Second, foldHLS: true, upstream6: true, share: true, burst: 64 << 10, burstTime: 12 * time.Second, linger: 300 * time.Millisecond, privateTargets: true})
	srv := httptest.NewServer(handler{p, scheme})
	t.Cleanup(srv.Close)
	return p, srv
}

// through sends a request for the station's address the way the radio does: unchanged,
// but over a connection to the proxy.
func through(px *httptest.Server, stationURL string, header ...string) (*http.Response, error) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, px.Listener.Addr().String())
		},
		DisableKeepAlives: true,
	}
	req, _ := http.NewRequest("GET", strings.Replace(stationURL, "https://", "http://", 1), nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return tr.RoundTrip(req)
}

func TestHTTPSStationOverPlainHTTP(t *testing.T) {
	station := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/live.mp3?a=b%20c" {
			t.Errorf("station asked for %s", r.URL.RequestURI())
		}
		if r.Header.Get("Icy-MetaData") != "1" {
			t.Errorf("Icy-MetaData did not arrive: %v", r.Header)
		}
		w.Header().Set("icy-metaint", "16000")
		w.Header().Set("Content-Type", "audio/mpeg")
		io.WriteString(w, "audio-bytes")
	}))
	defer station.Close()
	p, px := testProxy(t, "https")
	p.client.Transport = trustStation(p, station)

	resp, err := through(px, station.URL+"/live.mp3?a=b%20c", "Icy-MetaData", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "audio-bytes" || resp.Header.Get("Icy-Metaint") != "16000" {
		t.Errorf("got %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if tm := resp.Header.Get("X-Media-Proxy-Timing"); !strings.Contains(tm, "headers=") || !strings.Contains(tm, "ttfb=") {
		t.Errorf("timing header: %q", tm)
	}
	if got, want := resp.Header.Get("X-Media-Proxy-Upstream"), strings.TrimPrefix(station.URL, "https://"); got != want {
		t.Errorf("upstream header %q, want %q", got, want)
	}
}

// The client follows redirects itself, through the proxy again
func TestRedirectIsPassedOn(t *testing.T) {
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example.com/live", http.StatusFound)
	}))
	defer station.Close()
	_, px := testProxy(t, "http")
	resp, err := through(px, station.URL+"/old")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "https://elsewhere.example.com/live" {
		t.Errorf("got %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// SHOUTcast v1 answers "ICY 200 OK"
func TestICYAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 2048)
				c.Read(buf)
				io.WriteString(c, "ICY 200 OK\r\nicy-name:Old\r\ncontent-type:audio/mpeg\r\nicy-metaint:8192\r\n\r\nmp3mp3mp3")
			}()
		}
	}()
	_, px := testProxy(t, "http")
	resp, err := through(px, "http://"+ln.Addr().String()+"/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "mp3mp3mp3" || resp.Header.Get("Icy-Name") != "Old" {
		t.Errorf("got %d %q %v", resp.StatusCode, body, resp.Header)
	}
}

func TestUpstreamErrorIs502(t *testing.T) {
	_, px := testProxy(t, "http")
	resp, err := through(px, "http://127.0.0.1:1/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("got %d", resp.StatusCode)
	}
}

// Asked for by its own address, the proxy shows its status instead of calling itself
func TestOwnAddressIsStatus(t *testing.T) {
	_, px := testProxy(t, "http")
	resp, err := http.Get(px.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ok\n" {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
}

func TestSilentUpstreamIsDropped(t *testing.T) {
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		io.WriteString(w, "start")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer station.Close()
	_, px := testProxy(t, "http")
	start := time.Now()
	resp, err := through(px, station.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body)
	if d := time.Since(start); d < time.Second || d > 5*time.Second {
		t.Errorf("stream closed after %s, expected about 2 s", d)
	}
}

// One port serves both kinds of station when the client names the scheme in a header
func TestSchemeFromHeader(t *testing.T) {
	station := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-Proto") != "" {
			t.Errorf("the header reached the station: %v", r.Header)
		}
		io.WriteString(w, "over tls")
	}))
	defer station.Close()
	p, px := testProxy(t, "http")
	p.client.Transport = trustStation(p, station)
	resp, err := through(px, station.URL+"/live", "X-Forwarded-Proto", "https")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(body) != "over tls" {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
}

// The way clients talk to any HTTP proxy: the whole address in the request line. Here an
// https address is allowed too, and the proxy makes the encrypted connection.
func TestAddressInRequestLine(t *testing.T) {
	station := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/live?x=1" || r.Host == "" {
			t.Errorf("station asked for %s on %q", r.URL.RequestURI(), r.Host)
		}
		io.WriteString(w, "over tls")
	}))
	defer station.Close()
	p, px := testProxy(t, "http")
	p.client.Transport = trustStation(p, station)

	conn, err := net.Dial("tcp", px.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET %s/live?x=1 HTTP/1.1\r\nHost: %s\r\n\r\n", station.URL, strings.TrimPrefix(station.URL, "https://"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(body) != "over tls" {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
}

func TestLimits(t *testing.T) {
	station := newLiveStation(t)
	p, px := testProxy(t, "http")
	p.cfg.share = false
	p.limits.perClient = 2
	var open []*http.Response
	for i := 0; i < 3; i++ {
		resp, err := through(px, station.URL+"/live")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		open = append(open, resp)
	}
	if open[0].StatusCode != 200 || open[1].StatusCode != 200 || open[2].StatusCode != http.StatusTooManyRequests {
		t.Errorf("three streams at once with a limit of two: %d %d %d", open[0].StatusCode, open[1].StatusCode, open[2].StatusCode)
	}
	// a place is free again when a stream ends
	open[0].Body.Close()
	for i := 0; ; i++ {
		resp, err := through(px, station.URL+"/live")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == 200 {
			break
		}
		if i > 100 {
			t.Fatal("no place freed after a stream ended")
		}
		time.Sleep(10 * time.Millisecond)
	}

	p.limits.mu.Lock()
	p.limits.perClient, p.limits.perMinute, p.limits.starts = 0, 3, map[string][]time.Time{}
	p.limits.mu.Unlock()
	codes := ""
	for i := 0; i < 5; i++ {
		resp, err := through(px, "http://127.0.0.1:1/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		codes += fmt.Sprint(resp.StatusCode, " ")
	}
	if codes != "502 502 502 429 429 " {
		t.Errorf("five requests with three a minute allowed: %s", codes)
	}
}

func TestPrivateTargetsRefused(t *testing.T) {
	station := newLiveStation(t)
	p := newProxy(config{idle: 2 * time.Second, upstream6: true})
	px := httptest.NewServer(handler{p, "http"})
	defer px.Close()
	conn, err := net.Dial("tcp", px.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET %s/live HTTP/1.1\r\nHost: %s\r\n\r\n", station.URL, strings.TrimPrefix(station.URL, "http://"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || station.total.Load() != 0 {
		t.Errorf("a station on this machine: status %d, %d connections made", resp.StatusCode, station.total.Load())
	}
}

// Behind a port mapping, as in Docker, the proxy is asked for its pages under a name and a
// port it does not know as its own
func TestOwnPagesBehindPortMapping(t *testing.T) {
	p := newProxy(config{idle: 2 * time.Second, upstream6: true})
	px := httptest.NewServer(handler{p, "http"})
	defer px.Close()
	for _, host := range []string{"192.168.1.20:18787", "nas:9000", "proxy.lan", "localhost:1"} {
		req, _ := http.NewRequest("GET", px.URL+"/healthz", nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "ok\n" {
			t.Errorf("Host %s: got %d %q", host, resp.StatusCode, body)
		}
	}
}

// CONNECT, as ordinary proxies carry https: bytes both ways, the client does the TLS
func TestConnectTunnel(t *testing.T) {
	station := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "through the tunnel")
	}))
	defer station.Close()
	_, px := testProxy(t, "http")
	proxyURL, _ := url.Parse(px.URL)
	client := station.Client()
	client.Transport.(*http.Transport).Proxy = http.ProxyURL(proxyURL)
	resp, err := client.Get(station.URL + "/live")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(body) != "through the tunnel" {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}

	// The status page then says that a client is set up as for an ordinary proxy, and how to do better
	page, err := http.Get(px.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, want := range []string{`"ssl://` + proxyURL.Host + `";`, "1 request since the start came as a tunnel"} {
		if !strings.Contains(string(html), want) {
			t.Errorf("the status page lacks %q", want)
		}
	}
}
