# ssl-media-proxy

A small proxy for internet radios built on microcontrollers. The radio sends a plain HTTP
request to the proxy on the local network, and the proxy does what is hard on a small chip:

- the TLS handshake and the certificate check, and the connection across the internet on a
  full TCP stack;
- HLS: it plays the playlist itself and sends the radio one continuous AAC or MP3 stream,
  with song titles;
- one connection to a station however many radios play it;
- a clear refusal, with the reason, for what cannot be played.

It is one program without dependencies, written in Go. It needs no ffmpeg.

## How a client uses it

As it would use any HTTP proxy: it connects to the proxy, port 8787, and gives the whole
address of the station in the request line. The one thing that is new is that an `https://`
address is allowed there too, and the proxy then makes the encrypted connection:

    GET https://example.com/live.mp3 HTTP/1.1
    Host: example.com

For `http://` addresses this is exactly what HTTP proxies do, so any client with a proxy
setting can use it for those. Try it with curl:

    curl -x http://proxy:8787 http://example.com:8000/live
    curl --request-target https://example.com/live.mp3 http://proxy:8787

It is also an ordinary HTTP proxy for clients that know nothing else: `CONNECT host:443`
opens a plain tunnel, as on any proxy. The client then does its TLS itself and gets none of
what is described below, but all its streams can go one way.

A client that can do neither has two other ways. It can send the request as it would to the
station (`GET /live.mp3`, `Host: example.com`) and add the header `X-Forwarded-Proto: https`;
without the header the proxy uses http. Or the proxy can be started with a second port,
`-tls :8788`, where every such request goes to the station over https.

## What it does to the traffic

Nothing more than it must:

- Request and answer headers pass through, so ICY metadata works.
- Redirects and station playlists go back to the client untouched. Its follow-up requests
  come through the proxy the same way.
- HLS is the exception (see below).
- Old SHOUTcast servers that answer `ICY 200 OK` are understood.
- The answer is never chunked; the stream ends when the connection closes.
- A stream on which nothing moved for 30 s (`-idle`) is closed, so the radio reconnects.
- Each answer carries two headers about the station's side:
  `X-Media-Proxy-Timing: dns=27 connect=141 tls=147 headers=895 ttfb=912`, in ms (`headers`
  and `ttfb` are counted from the client's request to the station's answer headers and to
  its first byte of content; the proxy holds its own answer back until that byte), and
  `X-Media-Proxy-Upstream: 203.0.113.7:443`, the address the station was reached at. For
  HLS these describe the first segment.

## HLS

HLS is a playlist of short files that the player fetches one after another, and small radios
are bad at it. When the answer to a request is an HLS playlist, the proxy plays the HLS
itself and sends the client one continuous `audio/aac` or `audio/mpeg` stream, as an
ordinary station would. It needs no ffmpeg or other program. The proxy:

- picks the audio variant of a master playlist;
- follows the live playlist, starting about 12 s of audio (and at least three segments)
  before its end, as far as the playlist reaches back, so the client has that much in hand;
  it reloads the playlist every target duration, counted from the previous reload;
- takes the audio out of MPEG-TS segments (AAC or MP3, also next to a video track);
- turns fragmented MP4 (CMAF) segments with AAC into plain AAC frames, using the settings
  from the initialisation segment;
- strips the ID3 tags around segments of bare AAC or MP3, whatever the server labels them;
- decrypts AES-128 segments;
- passes on song titles: a client that sends `Icy-MetaData: 1` gets them as ICY metadata
  (`StreamTitle`), as from an Icecast station. They are read from the ID3 tags of the
  segments, from the metadata track of MPEG-TS, from event messages in MP4 segments, or
  from the text of the playlist entries.
  About one HLS station in six says what it plays.

What it cannot fold (other codecs such as FLAC in MP4, sample encryption, segments that are
byte ranges of one file) is passed on as it
came, and the log and the status page say why. `-hls=false` switches this off.

## When a station cannot be played

The proxy holds its answer until the station's first audio arrives, so it knows a good deal
before it has to say anything. What it can see will not play it refuses with a status and a
short reason, instead of passing on something the radio would choke on or wait for:

| Status | When | Reason, for example |
| --- | --- | --- |
| 415 Unsupported Media Type | HLS in a codec it cannot turn into AAC or MP3, or without audio | `FLAC in MP4 segments` |
| 410 Gone | a web page where the stream should be | `a web page, not a stream` |
| 402 Payment Required | HLS encrypted with keys that are not for everyone | `encrypted stream (SAMPLE-AES)` |
| 501 Not Implemented | a kind of HLS the proxy does not do | `HLS with byte-range segments` |
| 502 Bad Gateway | the station, or a part of it, refused or failed | `variant playlist: the station answered 404 Not Found` |
| 504 Gateway Timeout | the station answers, but no audio comes, or only a trickle | `trickle: 230 B/s` |

The reason is in the status line (`HTTP/1.1 415 FLAC in MP4 segments`), in the header
`X-Media-Proxy-Reason` and in the body. A station's own error (its 404, say) is passed on as it is.

Before calling something a web page the proxy asks once more with a player's User-Agent:
SHOUTcast servers show browsers a page and give players the stream.

A refusal is remembered for 20 s (`-remember`). Radios keep asking for a station that does
not play; in that time they get the same answer at once, marked `X-Media-Proxy-Remembered: 1`,
and the station is not asked again. `-passthrough` switches the refusing off: then what
cannot be converted goes to the client as it came.

## One connection per station

When several clients play the same station, the proxy plays it once. The first client opens
the station; the others join the running stream:

- A client that joins is first sent the audio that came in over the last 12 s (`-burst-time`),
  and at least 64 KB (`-burst`), starting at a frame. It then has as much in hand as the
  client that started the stream, even when the source delivers in lumps seconds apart.
- Every client gets ICY metadata blocks of its own, so a joiner sees the current title
  straight away.
- A client that reads too slowly is dropped alone.
- When the last client leaves, the station connection is kept for 10 s (`-linger`), so
  switching away and back is instant.

This is done for live MP3 and AAC streams and for HLS, which can be joined in the middle.
Ogg and FLAC streams, files and anything else get a connection per client. The station sees
one listener however many clients play it; `-share=false` gives every client its own
connection again.

## Status

`http://proxy:8787/` (the proxy asked as a web server, by a local name or address) lists the streams playing now and the last hundred finished ones, with
start times and the state of each upstream connection. `/status.json` has the same as JSON,
`/healthz` answers `ok`.

## Installing

It is one program without dependencies, so it also suits a Raspberry Pi left in a corner.

- **Debian, Ubuntu, Raspberry Pi OS:** `sudo apt install ./ssl-media-proxy_<version>_<arch>.deb`
  from the releases (`arm64` for a 64-bit Pi, `armhf` for a 32-bit one). The service starts
  by itself; options go in `/etc/ssl-media-proxy/ssl-media-proxy.env`.
- **Fedora and the like:** the `.rpm` from the releases.
- **Anything else** (macOS, Windows, FreeBSD, other Linux): unpack the archive for the
  platform and run `ssl-media-proxy`.
- **Docker:** `docker compose up -d` with the `docker-compose.yml` here.
- **From source:** `make install` builds it and sets up the same systemd service.

Options: `-http :8787`, `-tls` (a second port, off unless given), `-clients` (networks allowed to use the proxy; private
addresses by default), `-private-targets` (also fetch from private addresses), `-per-client 4`, `-max-streams 64`,
`-per-minute 120`, `-passthrough`, `-remember 20s`, `-idle 30s`,
`-hls=false`, `-share=false`, `-burst 64` (KB), `-burst-time 12s`, `-linger 10s`, `-listen6` (accept clients over IPv6 too; by default only IPv4, which is all
these radios speak), `-upstream6=false` (reach stations over IPv4 only), `-user-agent`,
`-version`.

There is no authentication, so it is for a trusted network, and it is built to be of
little use to anyone who would turn it on others:

- only clients with private addresses are served (`-clients`), and only over IPv4;
- it does not fetch from private or loopback addresses, so it cannot be used to reach
  machines of its own network (`-private-targets` allows it, for a station on the LAN);
- a client may have 4 streams open and start 120 requests a minute, and the proxy carries
  64 streams in all; beyond that it answers 429 or 503. A radio needs one stream.

## Building

    make test
    make dist         # every platform's release files into dist/

`packaging/build.sh` builds archives for Linux (amd64, arm64, armv7, armv6, 386, riscv64),
FreeBSD, macOS and Windows, and `.deb` and `.rpm` packages, with the Go version pinned in
`.go-version`, so the same commit gives the same files anywhere. The workflows in `.gitea`
and `.github` run it on every push to main and attach the files to a release for every tag
`v1.2.3`; on GitHub a tag also publishes a Docker image for amd64, arm64, arm/v7 and arm/v6.
