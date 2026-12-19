// ssl-media-proxy is a small forward proxy for internet radios built on microcontrollers.
// The radio sends a plain HTTP request; the proxy does the TLS handshake and carries the
// internet side of the connection on this machine's TCP stack.
//
// The radio asks it as it would ask any HTTP proxy, on port 8787, with the whole address of
// the station in the request line; an https:// address is allowed there too.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type config struct {
	listenHTTP     string        // requests here go to the station over http
	listenTLS      string        // requests here go to the station over https
	clients        []*net.IPNet  // who may use the proxy; none = private addresses
	privateTargets bool          // also fetch from private and loopback addresses
	passthrough    bool          // pass on what cannot be played instead of refusing it
	remember       time.Duration // how long a refusal is repeated without asking the station
	perClient      int           // streams one client may have open
	maxStreams     int           // streams in all
	perMinute      int           // requests one client may start in a minute
	idle           time.Duration
	foldHLS        bool          // play HLS for the client and send it one continuous stream
	share          bool          // one station connection for all clients playing it
	burst          int           // bytes of recent audio a joining client is sent first, at least
	burstTime      time.Duration // and the audio that came in over this last time
	linger         time.Duration // how long a shared connection outlives its last client
	listen6        bool          // accept clients over IPv6 as well
	upstream6      bool          // reach stations over IPv6 when they have such an address
	userAgent      string
}

// Set by the release build
var version = "dev"

func main() {
	var cfg config
	var clients string
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.StringVar(&cfg.listenHTTP, "http", ":8787", "listen here; requests go on over http, or over https when they carry X-Forwarded-Proto: https")
	flag.StringVar(&cfg.listenTLS, "tls", "", "a second port, such as :8788, whose requests always go on over https: for clients that can neither write https:// in the request line nor add a header; none unless given")
	flag.StringVar(&clients, "clients", "",
		"comma separated networks allowed to use the proxy (empty: private, link-local and loopback addresses)")
	flag.BoolVar(&cfg.privateTargets, "private-targets", false, "also fetch from private and loopback addresses (off: the proxy cannot be used to reach machines of its own network)")
	flag.BoolVar(&cfg.passthrough, "passthrough", false, "pass on what the proxy sees cannot be played (HLS it cannot convert, web pages, trickling streams) instead of answering with a status and a reason")
	flag.DurationVar(&cfg.remember, "remember", 20*time.Second, "repeat a refusal for this long without asking the station again; 0 to always ask")
	flag.IntVar(&cfg.perClient, "per-client", 4, "streams one client may have open at once; 0 for no limit")
	flag.IntVar(&cfg.maxStreams, "max-streams", 64, "streams open at once in all; 0 for no limit")
	flag.IntVar(&cfg.perMinute, "per-minute", 120, "requests one client may start in a minute; 0 for no limit")
	flag.DurationVar(&cfg.idle, "idle", 30*time.Second, "close a stream when no data moved for this long")
	flag.BoolVar(&cfg.foldHLS, "hls", true, "turn HLS streams into one continuous AAC or MP3 stream")
	flag.BoolVar(&cfg.share, "share", true, "play a station once for all clients that ask for it (MP3, AAC and HLS)")
	burstKB := flag.Int("burst", 64, "kilobytes of recent audio sent first to a client that joins a shared stream, at least")
	flag.DurationVar(&cfg.burstTime, "burst-time", 12*time.Second, "a client that joins a shared stream is first sent the audio that came in over this last time")
	flag.DurationVar(&cfg.linger, "linger", 10*time.Second, "keep a shared station connection this long after its last client left")
	flag.BoolVar(&cfg.listen6, "listen6", false, "accept clients over IPv6 as well (the radios this is for speak only IPv4)")
	flag.BoolVar(&cfg.upstream6, "upstream6", true, "reach stations over IPv6 when they have such an address; -upstream6=false for IPv4 only")
	flag.StringVar(&cfg.userAgent, "user-agent", "", "replace the client's User-Agent (empty: pass it through)")
	flag.Parse()
	cfg.burst = *burstKB << 10
	if *showVersion {
		fmt.Println("ssl-media-proxy", version)
		return
	}

	for _, s := range strings.Split(clients, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			log.Fatalf("-clients: %v", err)
		}
		cfg.clients = append(cfg.clients, n)
	}

	p := newProxy(cfg)
	servers := []*http.Server{
		{Addr: cfg.listenHTTP, Handler: handler{p, "http"}, ReadHeaderTimeout: 10 * time.Second},
	}
	if cfg.listenTLS != "" {
		servers = append(servers, &http.Server{Addr: cfg.listenTLS, Handler: handler{p, "https"}, ReadHeaderTimeout: 10 * time.Second})
	}

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		for _, srv := range servers {
			srv.Close() // streams never end on their own
		}
	}()

	errs := make(chan error, len(servers))
	for _, srv := range servers {
		network := "tcp4"
		if cfg.listen6 {
			network = "tcp"
		}
		ln, err := net.Listen(network, srv.Addr)
		if err != nil {
			log.Fatal(err)
		}
		go func() { errs <- srv.Serve(ln) }()
	}
	log.Printf("ssl-media-proxy %s listening on %s", version, cfg.listenHTTP)
	if cfg.listenTLS != "" {
		log.Printf("and on %s, where every request goes on over https", cfg.listenTLS)
	}
	for range servers {
		if err := <-errs; err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}
}
