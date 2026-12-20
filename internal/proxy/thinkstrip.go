package proxy

import "bytes"

const (
	thinkOpenTag  = "<think>"
	thinkCloseTag = "</think>"
)

// ThinkStripper removes literal thinking spans while preserving other bytes.
// Only a possible prefix of the next tag is retained across reads.
type ThinkStripper struct {
	insideThinkTag bool
	pending        [len(thinkCloseTag) - 1]byte
	pendingLen     int
}

func NewThinkStripper() *ThinkStripper {
	return &ThinkStripper{}
}

// Process returns the visible bytes from chunk without modifying chunk.
func (t *ThinkStripper) Process(chunk []byte) []byte {
	if len(chunk) == 0 {
		return nil
	}
	if t.pendingLen > 0 {
		chunk = append(bytes.Clone(t.pending[:t.pendingLen]), chunk...)
		t.pendingLen = 0
	}
	var visible []byte
	for len(chunk) > 0 {
		tag := thinkOpenTag
		if t.insideThinkTag {
			tag = thinkCloseTag
		}
		start := bytes.Index(chunk, []byte(tag))
		if start < 0 {
			// A tag can start near the end of this chunk and finish in the next.
			for n := min(len(chunk), len(tag)-1); n > 0; n-- {
				if bytes.Equal(chunk[len(chunk)-n:], []byte(tag[:n])) {
					t.pendingLen = copy(t.pending[:], chunk[len(chunk)-n:])
					chunk = chunk[:len(chunk)-n]
					break
				}
			}
			if !t.insideThinkTag {
				if len(visible) == 0 {
					return chunk
				}
				visible = append(visible, chunk...)
			}
			break
		}
		if !t.insideThinkTag {
			visible = append(visible, chunk[:start]...)
		}
		chunk = chunk[start+len(tag):]
		t.insideThinkTag = !t.insideThinkTag
	}
	return visible
}

// Unterminated reports whether a thinking span has opened but has yet to close.
func (t *ThinkStripper) Unterminated() bool {
	return t.insideThinkTag
}

// Flush releases an incomplete opening tag as literal text. An open span
// remains a truncation error and its contents are discarded.
func (t *ThinkStripper) Flush() (forward []byte, unterminated bool) {
	if t.insideThinkTag {
		return nil, true
	}
	forward = bytes.Clone(t.pending[:t.pendingLen])
	t.pendingLen = 0
	if len(forward) == 0 {
		return nil, false
	}
	return forward, false
}
