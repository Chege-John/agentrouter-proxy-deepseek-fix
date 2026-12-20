package proxy

import (
	"bytes"
	"strings"
	"testing"
)

func FuzzSSEFramingChunkBoundaries(f *testing.F) {
	f.Add("data: text\n\r\ndata: null\r\rdata: [DONE]\r\n\npartial", uint8(3))
	f.Add("event: ping\r\n\r\n: comment\n\ndata: é\n\n", uint8(1))
	f.Fuzz(func(t *testing.T, wire string, width uint8) {
		if len(wire) > 64<<10 {
			t.Skip()
		}
		data := []byte(wire)
		var whole, fragmented sseFrames
		want, tooLarge := whole.consume(data, true, true)
		if tooLarge {
			t.Fatal("small input exceeded frame limit")
		}
		var got []byte
		step := int(width) + 1
		for start := 0; start < len(data); start += step {
			out, tooLarge := fragmented.consume(data[start:min(start+step, len(data))], false, true)
			if tooLarge {
				t.Fatal("small fragment exceeded frame limit")
			}
			got = append(got, out...)
		}
		last, _ := fragmented.consume(nil, true, true)
		got = append(got, last...)
		if !bytes.Equal(got, want) || !bytes.Equal(fragmented.pending, whole.pending) {
			t.Fatalf("wire=%q got=%q pending=%q want=%q pending=%q", wire, got, fragmented.pending, want, whole.pending)
		}
	})
}

func TestSSEFramingSizeBoundary(t *testing.T) {
	for _, delta := range []int{-1, 0, 1} {
		data := strings.Repeat("a", maxSSEFrameBytes+delta)
		for _, lines := range []string{"\r\r", "\r\n\r\n", "\n\r\n", "\n\n"} {
			var frames sseFrames
			_, tooLarge := frames.consume([]byte(data), false, false)
			if tooLarge != (delta > 0) {
				t.Fatalf("size delta %d returned tooLarge=%t", delta, tooLarge)
			}
			if tooLarge {
				continue
			}
			var ready []byte
			for i := range len(lines) {
				chunk, large := frames.consume([]byte(lines[i:i+1]), i == len(lines)-1, false)
				if large {
					t.Fatalf("size delta %d rejected delimiter %q", delta, lines)
				}
				ready = append(ready, chunk...)
			}
			if string(ready) != data+lines {
				t.Fatalf("size delta %d with delimiter %q forwarded %d bytes", delta, lines, len(ready))
			}
		}
	}
}
