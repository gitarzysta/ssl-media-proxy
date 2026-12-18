package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
)

// HLS with fragmented MP4 (CMAF) segments: the settings of the AAC track are in an
// initialisation segment (the address in #EXT-X-MAP), and every media segment is a list of
// frame sizes followed by the bare frames. A plain AAC stream is made by putting an ADTS
// header in front of each frame. Nothing is decoded.

// mp4Track is what the initialisation segment says about the audio track
type mp4Track struct {
	id          uint32
	profile     byte // ADTS: audio object type - 1
	freqIndex   byte
	channels    byte
	defaultSize uint32 // frame size when a fragment gives none
}

// boxes calls fn for every box in b, with its type and its content
func boxes(b []byte, fn func(kind string, body []byte)) {
	for len(b) >= 8 {
		n := uint64(binary.BigEndian.Uint32(b))
		head := uint64(8)
		switch n {
		case 1:
			if len(b) < 16 {
				return
			}
			n, head = binary.BigEndian.Uint64(b[8:]), 16
		case 0:
			n = uint64(len(b))
		}
		if n < head || n > uint64(len(b)) {
			return
		}
		fn(string(b[4:8]), b[head:n])
		b = b[n:]
	}
}

// box gives the content of the first box of that type in b, nil when there is none
func box(b []byte, kind string) []byte {
	var found []byte
	boxes(b, func(k string, body []byte) {
		if k == kind && found == nil {
			found = body
		}
	})
	return found
}

// isMP4 tells a segment of fragmented MP4 by its first box
func isMP4(b []byte) bool {
	if len(b) < 8 {
		return false
	}
	switch string(b[4:8]) {
	case "ftyp", "styp", "moof", "sidx", "emsg", "prft":
		return true
	}
	return false
}

// parseMP4Init finds the AAC track in an initialisation segment
func parseMP4Init(b []byte) (*mp4Track, error) {
	moov := box(b, "moov")
	if moov == nil {
		return nil, errors.New("no moov box in the initialisation segment")
	}
	var track *mp4Track
	other := ""
	boxes(moov, func(kind string, trak []byte) {
		if kind != "trak" || track != nil {
			return
		}
		tkhd := box(trak, "tkhd")
		stsd := box(box(box(box(trak, "mdia"), "minf"), "stbl"), "stsd")
		if len(tkhd) < 24 || len(stsd) < 16 {
			return
		}
		id := binary.BigEndian.Uint32(tkhd[12:])
		if tkhd[0] == 1 { // 64-bit times
			if len(tkhd) < 32 {
				return
			}
			id = binary.BigEndian.Uint32(tkhd[20:])
		}
		// stsd: version and flags, entry count, then the sample entries
		boxes(stsd[8:], func(format string, entry []byte) {
			if format != "mp4a" {
				other = format
				return
			}
			if len(entry) < 28 {
				return
			}
			if t := parseESDS(box(entry[28:], "esds")); t != nil {
				t.id = id
				track = t
			}
		})
	})
	if track == nil {
		switch other {
		case "":
			return nil, refuse(http.StatusUnsupportedMediaType, "no audio track")
		case "fLaC":
			return nil, refuse(http.StatusUnsupportedMediaType, "FLAC in MP4 segments")
		case "avc1", "avc3", "hvc1", "hev1", "av01", "vp09":
			return nil, refuse(http.StatusUnsupportedMediaType, "no audio track (%s video only)", other)
		case "enca", "encv":
			return nil, refuse(http.StatusPaymentRequired, "encrypted stream (%s)", other)
		}
		return nil, refuse(http.StatusUnsupportedMediaType, "%s audio in MP4 segments", strings.TrimSpace(other))
	}
	boxes(box(moov, "mvex"), func(kind string, trex []byte) {
		if kind == "trex" && len(trex) >= 24 && binary.BigEndian.Uint32(trex[4:]) == track.id {
			track.defaultSize = binary.BigEndian.Uint32(trex[16:])
		}
	})
	return track, nil
}

// parseESDS reads the AudioSpecificConfig out of an esds box: nested descriptors, each a
// tag, a length of one to four bytes and a body.
func parseESDS(b []byte) *mp4Track {
	if len(b) < 4 {
		return nil
	}
	b = b[4:] // version and flags
	next := func() (tag byte, body []byte) {
		if len(b) < 2 {
			return 0, nil
		}
		tag, b = b[0], b[1:]
		n := 0
		for i := 0; i < 4 && len(b) > 0; i++ {
			c := b[0]
			b = b[1:]
			n = n<<7 | int(c&0x7f)
			if c&0x80 == 0 {
				break
			}
		}
		n = min(n, len(b))
		return tag, b[:n]
	}
	tag, body := next()
	if tag != 0x03 || len(body) < 3 { // ES descriptor
		return nil
	}
	skip := 3
	if body[2]&0x80 != 0 {
		skip += 2
	}
	if body[2]&0x40 != 0 && len(body) > skip {
		skip += 1 + int(body[skip])
	}
	if body[2]&0x20 != 0 {
		skip += 2
	}
	if skip > len(body) {
		return nil
	}
	b = body[skip:]
	if tag, body = next(); tag != 0x04 || len(body) < 13 { // decoder configuration
		return nil
	}
	b = body[13:]
	tag, asc := next()
	if tag != 0x05 || len(asc) < 2 { // decoder specific info: the AudioSpecificConfig
		return nil
	}
	objectType := asc[0] >> 3
	freq := (asc[0]&7)<<1 | asc[1]>>7
	channels := asc[1] >> 3 & 0x0f
	if objectType == 5 || objectType == 29 {
		objectType = 2 // HE-AAC is announced as its AAC-LC core; the decoder finds the rest in the frames
	}
	if objectType < 1 || objectType > 4 || freq > 12 || channels == 0 || channels > 7 {
		return nil
	}
	return &mp4Track{profile: objectType - 1, freqIndex: freq, channels: channels}
}

// adtsHeader is the seven bytes that go in front of a bare AAC frame of n bytes
func (t *mp4Track) adtsHeader(n int) [7]byte {
	n += 7
	return [7]byte{
		0xff, 0xf1,
		t.profile<<6 | t.freqIndex<<2 | t.channels>>2,
		t.channels<<6 | byte(n>>11),
		byte(n >> 3),
		byte(n<<5) | 0x1f,
		0xfc,
	}
}

// frames turns a media segment into ADTS frames. It also returns the title, when the
// segment carries one in an event message with ID3 in it.
func (t *mp4Track) frames(seg []byte) (out []byte, title string, err error) {
	out = make([]byte, 0, len(seg)+len(seg)/32)
	offset := 0 // of the box being looked at, in seg
	moofAt := -1
	var moof []byte
	boxes(seg, func(kind string, body []byte) {
		start := offset
		size := boxSize(seg[offset:])
		offset += size
		switch kind {
		case "emsg":
			if i := bytes.Index(body, []byte("ID3")); i >= 0 {
				if s := id3Title(body[i:]); s != "" {
					title = s
				}
			}
		case "moof":
			moofAt, moof = start, body
		case "mdat":
			if moof == nil {
				return
			}
			mdatBody := start + size - len(body)
			if e := t.fragment(seg, moof, moofAt, mdatBody, &out); e != nil && err == nil {
				err = e
			}
			moof = nil
		}
	})
	if err == nil && len(out) == 0 {
		err = errors.New("no audio frames in the MP4 segment")
	}
	return out, title, err
}

// boxSize is the full length of the box b starts with
func boxSize(b []byte) int {
	n := uint64(binary.BigEndian.Uint32(b))
	switch n {
	case 1:
		n = binary.BigEndian.Uint64(b[8:])
	case 0:
		n = uint64(len(b))
	}
	return int(n)
}

// fragment appends the frames of one moof/mdat pair
func (t *mp4Track) fragment(seg, moof []byte, moofAt, mdatBody int, out *[]byte) error {
	var err error
	boxes(moof, func(kind string, traf []byte) {
		if kind != "traf" || err != nil {
			return
		}
		tfhd := box(traf, "tfhd")
		if len(tfhd) < 8 || binary.BigEndian.Uint32(tfhd[4:]) != t.id {
			return
		}
		flags := binary.BigEndian.Uint32(tfhd) & 0xffffff
		base := moofAt // as CMAF has it; an explicit base offset counts from the segment's start
		size := t.defaultSize
		p := tfhd[8:]
		for _, f := range []struct {
			bit uint32
			n   int
		}{{0x01, 8}, {0x02, 4}, {0x08, 4}, {0x10, 4}} {
			if flags&f.bit == 0 {
				continue
			}
			if len(p) < f.n {
				err = errors.New("short tfhd box")
				return
			}
			switch f.bit {
			case 0x01:
				base = int(binary.BigEndian.Uint64(p))
			case 0x10:
				size = binary.BigEndian.Uint32(p)
			}
			p = p[f.n:]
		}
		at := mdatBody // where the next run starts when it gives no offset
		boxes(traf, func(kind string, trun []byte) {
			if kind != "trun" || err != nil || len(trun) < 8 {
				return
			}
			tf := binary.BigEndian.Uint32(trun) & 0xffffff
			count := int(binary.BigEndian.Uint32(trun[4:]))
			p := trun[8:]
			if tf&0x01 != 0 { // data offset
				if len(p) < 4 {
					err = errors.New("short trun box")
					return
				}
				at = base + int(int32(binary.BigEndian.Uint32(p)))
				p = p[4:]
			}
			if tf&0x04 != 0 { // first sample flags
				p = p[min(4, len(p)):]
			}
			per := 0 // bytes of each sample's entry, and where its size is in it
			sizeAt := -1
			for _, f := range []uint32{0x100, 0x200, 0x400, 0x800} {
				if tf&f != 0 {
					if f == 0x200 {
						sizeAt = per
					}
					per += 4
				}
			}
			for i := 0; i < count; i++ {
				n := int(size)
				if sizeAt >= 0 {
					if len(p) < per {
						err = errors.New("short trun box")
						return
					}
					n = int(binary.BigEndian.Uint32(p[sizeAt:]))
				}
				p = p[min(per, len(p)):]
				if n <= 0 || n > 8191-7 || at < 0 || at+n > len(seg) {
					err = errors.New("a frame outside the MP4 segment")
					return
				}
				h := t.adtsHeader(n)
				*out = append(append(*out, h[:]...), seg[at:at+n]...)
				at += n
			}
		})
	})
	return err
}
