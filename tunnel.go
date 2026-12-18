package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// tunnel serves a CONNECT request, the way ordinary HTTP proxies carry https: it connects
// to the host and passes bytes both ways without looking at them. The client then does
// its TLS itself, so nothing of what the proxy does with streams applies (no HLS, no
// sharing, no titles, and the encryption stays on the client). It is here so that a client
// that only knows ordinary proxies can still send everything through this one; a client
// that asks with https:// in the request line gets the full service.
func (p *proxy) tunnel(w http.ResponseWriter, r *http.Request) {
	leave, status, why := p.limits.enter(r.RemoteAddr)
	if leave == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "ssl-media-proxy: "+why, status)
		return
	}
	defer leave()
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || host == "" || port == "" {
		http.Error(w, "CONNECT needs host:port", http.StatusBadRequest)
		return
	}
	st := p.begin(r, &url.URL{Scheme: "tunnel", Host: r.Host})
	defer p.end(st)
	st.setNote("tunnel: the client does its own TLS")
	p.tunnels.Add(1)

	ctx, cancel := context.WithTimeout(r.Context(), dialTimeout)
	up, err := p.dial(ctx, "tcp", r.Host)
	cancel()
	if err != nil {
		p.refuse(w, st, "", refusalFor("", err), false)
		return
	}
	defer up.Close()
	st.mu.Lock()
	st.upstream, st.status = up.RemoteAddr().String(), http.StatusOK
	st.headers = time.Since(st.started)
	st.up, _ = up.(*net.TCPConn)
	st.mu.Unlock()
	defer st.readLink()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "ssl-media-proxy: cannot take over the connection", http.StatusInternalServerError)
		return
	}
	conn, buffered, err := hj.Hijack()
	if err != nil {
		st.setEnd("client: " + err.Error())
		return
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		st.setEnd("client closed")
		return
	}

	// Both directions until one side ends or nothing has moved for the idle time
	idle := p.cfg.idle
	done := make(chan string, 2)
	pipe := func(dst, src net.Conn, first io.Reader, count bool, end string) {
		buf := make([]byte, 32<<10)
		for {
			var n int
			var err error
			if first != nil {
				if n, err = first.Read(buf); n == 0 {
					first, err = nil, nil
					continue
				}
				err = nil
			} else {
				src.SetReadDeadline(time.Now().Add(idle))
				n, err = src.Read(buf)
			}
			if n > 0 {
				dst.SetWriteDeadline(time.Now().Add(idle))
				if _, werr := dst.Write(buf[:n]); werr != nil {
					done <- end
					return
				}
				if count {
					st.bytes.Add(int64(n))
				}
			}
			if err != nil {
				done <- end
				return
			}
		}
	}
	// what the client sent right behind its CONNECT is already in the server's buffer
	var early io.Reader
	if n := buffered.Reader.Buffered(); n > 0 {
		early = io.LimitReader(buffered.Reader, int64(n))
	}
	go pipe(up, conn, early, false, "client closed")
	go pipe(conn, up, nil, true, "upstream closed")
	st.setEnd(<-done)
}
