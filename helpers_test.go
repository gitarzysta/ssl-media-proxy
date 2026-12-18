package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
)

// trustStation gives the proxy a transport that accepts the test station's certificate
func trustStation(p *proxy, station *httptest.Server) http.RoundTripper {
	tr := p.client.Transport.(*http.Transport).Clone()
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		tc := tls.Client(c, &tls.Config{RootCAs: station.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com"})
		if err := tc.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		return &icyConn{Conn: tc}, nil
	}
	return tr
}
