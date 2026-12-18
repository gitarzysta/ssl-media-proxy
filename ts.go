package main

// tsDemux takes the audio out of an MPEG transport stream: 188-byte packets in, the bare
// AAC (ADTS) or MP3 frames of the first audio track out. It keeps its place between
// segments, because a frame may be split across two of them.
type tsDemux struct {
	pmtPID   int // -1 until the PAT has been seen
	audioPID int // -1 until the PMT has been seen
	codec    string
	other    bool   // the PMT lists only tracks we cannot use
	synced   bool   // a frame start has been seen; before it there is only the tail of a lost one
	metaPID  int    // track of timed ID3 tags, -1 when there is none
	meta     []byte // the tag being collected
	title    string // the last title read from that track
}

func newTSDemux() *tsDemux { return &tsDemux{pmtPID: -1, audioPID: -1, metaPID: -1} }

const tsPacket = 188

// isTS: sync bytes where three packets would start
func isTS(b []byte) bool {
	if len(b) < tsPacket {
		return false
	}
	for i := 0; i < 3 && i*tsPacket < len(b); i++ {
		if b[i*tsPacket] != 0x47 {
			return false
		}
	}
	return true
}

// feed returns the audio carried in the packets of b
func (d *tsDemux) feed(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for ; len(b) >= tsPacket; b = b[tsPacket:] {
		pkt := b[:tsPacket]
		if pkt[0] != 0x47 {
			continue
		}
		pid := int(pkt[1]&0x1f)<<8 | int(pkt[2])
		start := pkt[1]&0x40 != 0
		payload := pkt[4:]
		switch pkt[3] >> 4 & 3 { // adaptation field control
		case 0, 2:
			continue // no payload
		case 3:
			n := int(payload[0]) + 1
			if n >= len(payload) {
				continue
			}
			payload = payload[n:]
		}
		switch {
		case pid == 0:
			d.readPAT(section(payload, start))
		case pid == d.pmtPID:
			d.readPMT(section(payload, start))
		case pid == d.audioPID:
			if start {
				if payload = pesPayload(payload); payload == nil {
					continue
				}
				d.synced = true
			}
			if !d.synced {
				continue
			}
			out = append(out, payload...)
		case pid == d.metaPID:
			if start {
				d.meta = append(d.meta[:0], pesPayload(payload)...)
			} else if len(d.meta) > 0 && len(d.meta) < 1<<16 {
				d.meta = append(d.meta, payload...)
			}
			if n := id3Size(d.meta); n > 0 && len(d.meta) >= n {
				if title := id3Title(d.meta); title != "" {
					d.title = title
				}
				d.meta = d.meta[:0]
			}
		}
	}
	return out
}

// pesPayload gives what follows the PES header that starts a packet's payload:
// 00 00 01, stream id, length (2), flags (2), header length, header
func pesPayload(payload []byte) []byte {
	if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 {
		return nil
	}
	n := 9 + int(payload[8])
	if n > len(payload) {
		return nil
	}
	return payload[n:]
}

// section gives the table that starts in this packet, or nil
func section(payload []byte, start bool) []byte {
	if !start || len(payload) < 1 {
		return nil
	}
	skip := 1 + int(payload[0]) // pointer field
	if skip+3 > len(payload) {
		return nil
	}
	s := payload[skip:]
	n := 3 + (int(s[1]&0x0f)<<8 | int(s[2]))
	if n > len(s) {
		n = len(s) // the tables of an audio stream fit one packet; take what is here
	}
	return s[:n]
}

func (d *tsDemux) readPAT(s []byte) {
	if len(s) < 12 || s[0] != 0 {
		return
	}
	for e := s[8 : len(s)-4]; len(e) >= 4; e = e[4:] {
		if program := int(e[0])<<8 | int(e[1]); program != 0 {
			d.pmtPID = int(e[2]&0x1f)<<8 | int(e[3])
			return
		}
	}
}

func (d *tsDemux) readPMT(s []byte) {
	if len(s) < 16 || s[0] != 2 || d.audioPID >= 0 {
		return
	}
	skip := 12 + (int(s[10]&0x0f)<<8 | int(s[11]))
	if skip > len(s)-4 {
		return
	}
	for e := s[skip : len(s)-4]; len(e) >= 5; {
		pid := int(e[1]&0x1f)<<8 | int(e[2])
		switch {
		case e[0] == 0x0f && d.audioPID < 0: // AAC in ADTS
			d.audioPID, d.codec = pid, "aac"
		case (e[0] == 0x03 || e[0] == 0x04) && d.audioPID < 0: // MPEG-1 and MPEG-2 audio
			d.audioPID, d.codec = pid, "mp3"
		case e[0] == 0x15: // timed metadata, which in HLS is ID3
			d.metaPID = pid
		}
		n := 5 + (int(e[3]&0x0f)<<8 | int(e[4]))
		if n > len(e) {
			break
		}
		e = e[n:]
	}
	d.other = d.audioPID < 0
}
