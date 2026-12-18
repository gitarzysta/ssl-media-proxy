package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// When the proxy can see that a station will not play, it says so with a status and a short
// reason instead of passing on something the radio would choke on or wait for:
//
//	415 Unsupported Media Type  a codec it cannot turn into AAC or MP3, or no audio at all
//	410 Gone                    a web page where the stream should be
//	402 Payment Required        encrypted with keys that are not for everyone
//	501 Not Implemented         a kind of HLS the proxy does not do
//	502 Bad Gateway             the station (or a part of it) refused, failed or is not there
//	504 Gateway Timeout         the station answers but no audio comes, or only a trickle
//
// The reason is in the status line, in the X-Media-Proxy-Reason header and in the body.
type refusal struct {
	status int
	reason string
	once   bool // not to be remembered: the next try may well go better
}

func (r *refusal) Error() string { return r.reason }

func refuse(status int, format string, args ...any) *refusal {
	return &refusal{status: status, reason: fmt.Sprintf(format, args...)}
}

// refusalFor makes a refusal of an error met while fetching part of a stream: what is
// one already stays, anything else is the station's failure.
func refusalFor(what string, err error) *refusal {
	var r *refusal
	if errors.As(err, &r) {
		if what != "" && (r.status == http.StatusBadGateway || r.status == http.StatusGatewayTimeout) {
			return &refusal{r.status, what + " " + r.reason, r.once} // which part of the station failed
		}
		return r
	}
	status := http.StatusBadGateway
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		status = http.StatusGatewayTimeout
	}
	// A name that did not resolve never reached the station, and resolvers have bad moments
	var dns *net.DNSError
	return &refusal{status, strings.TrimSpace(what + " " + cause(err)), errors.As(err, &dns)}
}

// cause is the error without Go's own wrapping: not `Get "https://long address": dial tcp…`
// but what went wrong.
func cause(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

// headerText makes a reason fit for a status line or a header: one line of plain ASCII
func headerText(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c == '\r' || c == '\n' || c == '\t':
			b.WriteByte(' ')
		case c < 0x20 || c > 0x7e:
			b.WriteByte('?')
		default:
			b.WriteRune(c)
		}
	}
	if b.Len() > 200 {
		return b.String()[:200]
	}
	return b.String()
}

// refuse answers the client with a refusal and remembers it for a while
func (p *proxy) refuse(w http.ResponseWriter, st *stream, key string, ref *refusal, remembered bool) {
	reason := headerText(ref.reason)
	st.setEnd("refused: " + reason)
	st.refused(ref.status)
	if !remembered && !ref.once {
		p.refusals.put(key, ref)
	}
	body := fmt.Sprintf("ssl-media-proxy: %d %s\n", ref.status, ref.reason)
	head := fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nX-Media-Proxy-Reason: %s\r\nX-Media-Proxy-Timing: %s\r\n",
		ref.status, reason, reason, st.timing())
	if up := st.upstreamAddr(); up != "" {
		head += "X-Media-Proxy-Upstream: " + up + "\r\n"
	}
	if remembered {
		head += "X-Media-Proxy-Remembered: 1\r\n"
	}
	head += fmt.Sprintf("Content-Length: %d\r\nConnection: close\r\n\r\n", len(body))

	// by hand, as the stream answers are: the standard library would not write our reason
	// into the status line
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, body, ref.status)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(conn, head+body)
}

// refusals remembers for a short time what the proxy refused. A radio that keeps asking for
// a station that does not play, as radios do, is then answered at once, and the station is
// not asked again each time.
type refusals struct {
	keep time.Duration // 0: nothing is remembered

	mu sync.Mutex
	m  map[string]remembered
}

type remembered struct {
	ref   *refusal
	until time.Time
}

func (c *refusals) put(key string, ref *refusal) {
	if c.keep <= 0 || key == "" {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]remembered{}
	}
	if len(c.m) >= 1024 {
		for k, v := range c.m {
			if now.After(v.until) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= 1024 {
			return
		}
	}
	c.m[key] = remembered{ref, now.Add(c.keep)}
}

func (c *refusals) get(key string) *refusal {
	if c.keep <= 0 || key == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[key]
	if !ok {
		return nil
	}
	if time.Now().After(v.until) {
		delete(c.m, key)
		return nil
	}
	return v.ref
}

// Limits of the check for a stream that says it is audio and then hardly sends any:
// this much must come within this time.
const (
	trickleBytes = 2048
	trickleWait  = 4 * time.Second
)

// isLiveAudio says whether the answer claims to be an endless audio stream
func isLiveAudio(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK || resp.ContentLength >= 0 {
		return false
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	return strings.HasPrefix(ct, "audio/") && !strings.Contains(ct, "mpegurl") && !strings.Contains(ct, "scpls") ||
		strings.HasPrefix(ct, "application/ogg")
}

// isWebPage says whether the answer is a page for people, which a radio cannot play
func isWebPage(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	return ct == "text/html" || ct == "application/xhtml+xml"
}

// toWebPage says whether the answer is a redirect of the kind SHOUTcast servers give
// browsers: to a page beside the stream, such as "index.html?sid=1"
func toWebPage(resp *http.Response) bool {
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return false
	}
	loc := resp.Header.Get("Location")
	return loc != "" && !strings.HasPrefix(loc, "/") && !strings.Contains(loc, "://")
}
