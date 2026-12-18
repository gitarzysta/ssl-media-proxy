package main

import (
	"encoding/json"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"
)

type streamView struct {
	ID        uint64   `json:"id"`
	Client    string   `json:"client"`
	Target    string   `json:"target"`
	Location  string   `json:"location,omitempty"`
	Note      string   `json:"note,omitempty"`
	Upstream  string   `json:"upstream,omitempty"`
	Listeners int      `json:"listeners,omitempty"` // clients on the same station connection, this one included
	Status    int      `json:"status"`
	Type      string   `json:"type"`
	Started   string   `json:"started"`
	Seconds   float64  `json:"seconds"`
	Bytes     int64    `json:"bytes"`
	Kbps      float64  `json:"kbps"`
	HeadersMs int64    `json:"headersMs"` // request received to the station's answer headers
	TTFBMs    int64    `json:"ttfbMs"`    // ... to its first byte of content
	DNSMs     int64    `json:"dnsMs"`
	ConnectMs int64    `json:"connectMs"`
	TLSMs     int64    `json:"tlsMs"`
	Resumed   bool     `json:"resumed"`
	Reused    bool     `json:"reused"`
	Link      linkInfo `json:"link"`
	End       string   `json:"end,omitempty"`
}

func (s *stream) view(live bool) streamView {
	if live {
		s.readLink()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	until := s.ended
	if live {
		until = time.Now()
	}
	v := streamView{
		ID: s.id, Client: s.client, Target: s.target, Status: s.status, Type: s.ctype,
		Started: s.started.Format(time.RFC3339), Seconds: until.Sub(s.started).Seconds(), Bytes: s.bytes.Load(),
		HeadersMs: ms(s.headers), TTFBMs: ms(s.ttfb), DNSMs: ms(s.dns), ConnectMs: ms(s.connect), TLSMs: ms(s.tls),
		Location: s.location, Note: s.note, Upstream: s.upstream, Resumed: s.resumed, Reused: s.reused, Link: s.link, End: s.end,
	}
	if s.hub != nil && s.hub.key != "" {
		v.Listeners = s.hub.listeners()
	}
	if v.Seconds > 0 {
		v.Kbps = float64(v.Bytes) * 8 / 1000 / v.Seconds
	}
	return v
}

type statusView struct {
	Since   string       `json:"since"`
	Version string       `json:"version"`
	Addr    string       `json:"-"`       // this proxy as the visitor reached it, for the examples on the page
	Tunnels int64        `json:"tunnels"` // CONNECT requests since the start: clients that did their own TLS
	Active  []streamView `json:"active"`
	Recent  []streamView `json:"recent"` // newest first
}

func (p *proxy) status() statusView {
	p.mu.Lock()
	active := make([]*stream, 0, len(p.active))
	for _, s := range p.active {
		active = append(active, s)
	}
	recent := append([]*stream(nil), p.recent...)
	p.mu.Unlock()

	sort.Slice(active, func(i, j int) bool { return active[i].id < active[j].id })
	v := statusView{Since: p.started.Format(time.RFC3339), Version: version, Tunnels: p.tunnels.Load(), Active: []streamView{}, Recent: []streamView{}}
	for _, s := range active {
		v.Active = append(v.Active, s.view(true))
	}
	for i := len(recent) - 1; i >= 0; i-- {
		v.Recent = append(v.Recent, recent[i].view(false))
	}
	return v
}

func (p *proxy) statusJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", " ")
	enc.Encode(p.status())
}

var statusTmpl = template.Must(template.New("status").Parse(`<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="5"><title>ssl-media-proxy</title>
<style>
:root{color-scheme:light dark}
body{font:14px system-ui,sans-serif;margin:16px}
table{border-collapse:collapse;width:100%}
th,td{text-align:left;padding:4px 8px;border-bottom:1px solid #8884;vertical-align:top}
td.n{text-align:right;white-space:nowrap}
.t{word-break:break-all}.dim{opacity:.65}
.wrap{overflow-x:auto}
pre{background:#8882;padding:8px 12px;border-radius:6px;overflow-x:auto}
details{margin:12px 0}summary{cursor:pointer;font-weight:600}
.warn{border-left:4px solid #c80;padding:4px 12px}
</style>
<h1>ssl-media-proxy</h1>
<details{{if or .Tunnels (not .Recent)}} open{{end}}>
<summary>How to use this proxy</summary>
<p>A radio gets the full service (the proxy makes the https connection, plays HLS, shares stations, passes titles on) when it
asks with the whole address of the station in the request line, <code>https://</code> included.</p>
<p>With the ESP32-audioI2S library, in a version that has the <code>proxy</code> field in <code>RequestPolicy</code>:</p>
<pre>Audio::RequestPolicy p = Audio::POLICY_CURRENT;
p.proxy = "ssl://{{.Addr}}";
audio.setRequestPolicy(p);</pre>
<p>Written as <code>"http://{{.Addr}}"</code> it also works, as with any HTTP proxy, but only half: http stations get the
full service, while https stations go through a tunnel, and the radio still does the encryption itself.</p>
<p>To try it from a computer:</p>
<pre>curl --request-target https://example.com/live.mp3 http://{{.Addr}} -o test.mp3
curl -x http://{{.Addr}} http://example.com:8000/live -o test.mp3</pre>
{{if .Tunnels}}<p class="warn">{{.Tunnels}} request{{if ne .Tunnels 1}}s{{end}} since the start came as a tunnel (CONNECT). Those clients are set up
as for an ordinary proxy and do their own TLS. They would start faster with <code>ssl://{{.Addr}}</code>.</p>{{end}}
</details>
<p class="dim">Version {{.Version}}, running since {{.Since}}. Times are in ms; "headers" and "first byte" are counted from the client's request.</p>
{{define "rows"}}{{range .}}<tr>
<td class="n">{{.ID}}</td><td>{{.Client}}</td>
<td class="t">{{.Target}}{{if .Upstream}}<br><span class="dim">at {{.Upstream}}</span>{{end}}{{if .Location}}<br><span class="dim">→ {{.Location}}</span>{{end}}</td>
<td>{{.Status}} {{.Type}}{{if .Note}}<br><span class="dim">{{.Note}}</span>{{end}}{{if gt .Listeners 1}}<br><span class="dim">shared by {{.Listeners}}</span>{{end}}</td>
<td class="n">{{.HeadersMs}} / {{.TTFBMs}}</td><td class="n">{{.DNSMs}} / {{.ConnectMs}} / {{.TLSMs}}{{if .Resumed}} r{{end}}{{if .Reused}} k{{end}}</td>
<td class="n">{{printf "%.0f" .Seconds}} s</td><td class="n">{{printf "%.0f" .Kbps}}</td>
<td class="n">{{if .Link.OK}}{{.Link.RTT.Milliseconds}} ms, {{.Link.OutOfOrder}}/{{.Link.SegsIn}}{{end}}</td>
<td>{{.End}}</td></tr>{{end}}{{end}}
{{define "head"}}<tr><th>#</th><th>Client</th><th>Target</th><th>Answer</th><th>Headers / first byte</th><th>DNS / TCP / TLS</th><th>Time</th><th>kbit/s</th><th>Upstream: RTT, out of order / segments</th><th>End</th></tr>{{end}}
<h2>Playing now ({{len .Active}})</h2>
<div class="wrap"><table>{{template "head"}}{{template "rows" .Active}}</table></div>
<h2>Finished</h2>
<div class="wrap"><table>{{template "head"}}{{template "rows" .Recent}}</table></div>
<p class="dim">r = TLS session resumed, k = connection reused. <a href="/status.json">JSON</a></p>
`))

func (p *proxy) statusPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	v := p.status()
	// The address in the browser's bar reached the proxy, so it is the one to put in a client
	if v.Addr = r.Host; !strings.Contains(v.Addr, ":") {
		v.Addr += ":80"
	}
	statusTmpl.Execute(w, v)
}
