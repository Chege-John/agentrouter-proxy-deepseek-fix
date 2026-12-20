package proxy

import "bytes"

// sseFrames holds the unfinished event and scans only newly received bytes.
// It preserves the wire line endings while recognizing LF, CRLF and CR.
type sseFrames struct {
	pending   []byte
	scanned   int
	lineStart int
}

func (f *sseFrames) consume(chunk []byte, atEnd, dropNull bool) (ready []byte, tooLarge bool) {
	data := chunk
	if len(f.pending) > 0 {
		data = append(f.pending, chunk...)
	}
	frameStart, keepStart := 0, 0
	var kept []byte
	for f.scanned < len(data) {
		rel := bytes.IndexAny(data[f.scanned:], "\r\n")
		if rel < 0 {
			f.scanned = len(data)
			break
		}
		end := f.scanned + rel
		if end-frameStart > maxSSEFrameBytes && end != f.lineStart {
			return nil, true
		}
		next := end + 1
		if data[end] == '\r' {
			if next == len(data) && !atEnd {
				f.scanned = end
				break
			}
			if next < len(data) && data[next] == '\n' {
				next++
			}
		}
		if end == f.lineStart {
			if dropNull {
				switch string(bytes.TrimSpace(data[frameStart:next])) {
				case "data: null", "data:null", "data:":
					kept = append(kept, data[keepStart:frameStart]...)
					keepStart = next
				}
			}
			frameStart = next
		}
		f.scanned, f.lineStart = next, next
	}

	// A trailing CR may still form a CRLF delimiter when the next read arrives.
	if f.scanned-frameStart > maxSSEFrameBytes && f.scanned != f.lineStart {
		return nil, true
	}
	if keepStart > 0 {
		ready = append(kept, data[keepStart:frameStart]...)
	} else {
		ready = data[:frameStart]
	}
	switch {
	case frameStart == len(data):
		f.pending = nil
	case frameStart > 0 || len(f.pending) == 0:
		f.pending = bytes.Clone(data[frameStart:])
	default:
		f.pending = data
	}
	f.scanned -= frameStart
	f.lineStart -= frameStart
	return ready, false
}
