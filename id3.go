package main

import (
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// HLS stations that say what is playing mostly do it in ID3 tags: in front of each segment
// of bare audio, or on a track of their own in a transport stream.

// id3Size gives the length of the ID3v2 tag b starts with, 0 when there is none
func id3Size(b []byte) int {
	if len(b) < 10 || string(b[:3]) != "ID3" {
		return 0
	}
	n := 10 + (int(b[6]&0x7f)<<21 | int(b[7]&0x7f)<<14 | int(b[8]&0x7f)<<7 | int(b[9]&0x7f))
	if b[5]&0x10 != 0 {
		n += 10 // footer
	}
	return n
}

// id3Title reads artist and title from the ID3v2 tags b starts with: "Artist - Title",
// one of them alone, or "" when the tags name neither.
func id3Title(b []byte) string {
	var artist, title string
	for {
		n := id3Size(b)
		if n == 0 || n > len(b) {
			break
		}
		a, t := id3Frames(b[:n])
		if a != "" {
			artist = a
		}
		if t != "" {
			title = t
		}
		b = b[n:]
	}
	return joinTitle(artist, title)
}

func joinTitle(artist, title string) string {
	artist, title = strings.TrimSpace(artist), strings.TrimSpace(title)
	switch {
	case artist != "" && title != "":
		return artist + " - " + title
	case title != "":
		return title
	}
	return artist
}

func id3Frames(tag []byte) (artist, title string) {
	version := tag[3]
	body := tag[10:]
	if tag[5]&0x10 != 0 && len(body) >= 10 {
		body = body[:len(body)-10]
	}
	if tag[5]&0x40 != 0 && len(body) >= 4 { // extended header
		n := int(body[0])<<24 | int(body[1])<<16 | int(body[2])<<8 | int(body[3])
		if version == 4 {
			n = int(body[0]&0x7f)<<21 | int(body[1]&0x7f)<<14 | int(body[2]&0x7f)<<7 | int(body[3]&0x7f)
		} else {
			n += 4
		}
		if n > len(body) {
			return
		}
		body = body[n:]
	}
	idLen, head := 4, 10
	if version == 2 {
		idLen, head = 3, 6
	}
	for len(body) >= head && body[0] != 0 {
		id := string(body[:idLen])
		var n int
		switch version {
		case 2:
			n = int(body[3])<<16 | int(body[4])<<8 | int(body[5])
		case 4:
			n = int(body[4]&0x7f)<<21 | int(body[5]&0x7f)<<14 | int(body[6]&0x7f)<<7 | int(body[7]&0x7f)
		default:
			n = int(body[4])<<24 | int(body[5])<<16 | int(body[6])<<8 | int(body[7])
		}
		if n < 0 || head+n > len(body) {
			return
		}
		data := body[head : head+n]
		switch id {
		case "TIT2", "TT2":
			title = id3Text(data)
		case "TPE1", "TP1":
			artist = id3Text(data)
		}
		body = body[head+n:]
	}
	return
}

// id3Text decodes a text frame: a byte for the encoding, then the text
func id3Text(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	enc, b := b[0], b[1:]
	var s string
	switch enc {
	case 1, 2: // UTF-16, with a byte order mark or big-endian
		big := enc == 2
		if len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe {
			big, b = false, b[2:]
		} else if len(b) >= 2 && b[0] == 0xfe && b[1] == 0xff {
			big, b = true, b[2:]
		}
		u := make([]uint16, 0, len(b)/2)
		for ; len(b) >= 2; b = b[2:] {
			c := uint16(b[0]) | uint16(b[1])<<8
			if big {
				c = uint16(b[0])<<8 | uint16(b[1])
			}
			if c == 0 {
				break
			}
			u = append(u, c)
		}
		s = string(utf16.Decode(u))
	case 3:
		s = string(b)
	default: // ISO 8859-1, though many stations put UTF-8 here
		if utf8.Valid(b) {
			s = string(b)
		} else {
			r := make([]rune, len(b))
			for i, c := range b {
				r[i] = rune(c)
			}
			s = string(r)
		}
	}
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return strings.ToValidUTF8(strings.TrimSpace(s), "")
}

// extinfTitle makes a title of the text after the duration in a playlist entry: free text
// ("Artist - Title") or attributes (title="…",artist="…").
func extinfTitle(s string) string {
	s = strings.TrimSpace(s)
	if strings.Contains(s, `="`) {
		a := attrs(s)
		return joinTitle(a["ARTIST"], a["TITLE"])
	}
	switch strings.ToLower(s) {
	case "no desc", "live", "-":
		return ""
	}
	if strings.Trim(s, "0123456789.") == "" {
		return ""
	}
	return s
}

// icyText is the metadata text of an ICY stream that announces a title
func icyText(title string) string {
	title = strings.ReplaceAll(title, "';", "’;") // would end the field early
	for len(title) > 240 {
		_, n := utf8.DecodeLastRuneInString(title)
		title = title[:len(title)-n]
	}
	return "StreamTitle='" + title + "';"
}

// streamTitle is the reverse: the title in a metadata text, "" when it names none
func streamTitle(meta string) string {
	const key = "StreamTitle='"
	i := strings.Index(meta, key)
	if i < 0 {
		return ""
	}
	rest := meta[i+len(key):]
	if end := strings.Index(rest, "';"); end >= 0 {
		return rest[:end]
	}
	return strings.TrimSuffix(rest, "'")
}

// icyBlock is a metadata block as it goes into the stream: a length byte in units of 16,
// then the text padded with zeros.
func icyBlock(text string) []byte {
	if len(text) > 255*16 {
		text = text[:255*16]
	}
	blocks := (len(text) + 15) / 16
	out := make([]byte, 1+blocks*16)
	out[0] = byte(blocks)
	copy(out[1:], text)
	return out
}
