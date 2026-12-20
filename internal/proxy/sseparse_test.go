package proxy

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func FuzzFrameClassifierChunkBoundaries(f *testing.F) {
	f.Add([]byte("event: response.completed\r\ndata: {\"type\":\r\ndata: \"response.completed\"}\r\n\r\n"), uint8(1))
	f.Add([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"こんにちは\"}}]}\n\ndata: [DONE]\n\n"), uint8(7))
	f.Add([]byte(": ping\r\revent: error\rdata: {\r\rdata: {\"choices\":["), uint8(2))
	f.Fuzz(func(t *testing.T, stream []byte, width uint8) {
		if len(stream) > 64<<10 {
			t.Skip()
		}
		whole := NewFrameClassifier(nil, nil)
		whole.Analyze(stream)
		whole.Flush()

		fragmented := NewFrameClassifier(nil, nil)
		size := int(width) + 1
		for offset := 0; offset < len(stream); offset += size {
			fragmented.Analyze(stream[offset:min(offset+size, len(stream))])
		}
		fragmented.Flush()
		if !reflect.DeepEqual(whole, fragmented) {
			t.Fatalf("classifier changed with chunk size %d\nwhole: %+v\nfragmented: %+v", size, whole, fragmented)
		}
	})
}

// classifierRecorder captures the classifier callbacks.
type classifierRecorder struct {
	stopCount int
	logs      []string
}

func newTestClassifier(t *testing.T) (*FrameClassifier, *classifierRecorder) {
	t.Helper()
	rec := &classifierRecorder{}
	c := NewFrameClassifier(func() { rec.stopCount++ }, func(format string, args ...any) {
		rec.logs = append(rec.logs, fmt.Sprintf(format, args...))
	})
	return c, rec
}

func TestFrameClassifierMessageStop(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("event: message_stop\ndata: {}\n\n"))
	if !c.SawMessageStop() {
		t.Error("SawMessageStop() = false, want true")
	}
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false, want true (message_stop is a field line)")
	}
	if rec.stopCount != 1 {
		t.Errorf("onMessageStop called %d times, want 1", rec.stopCount)
	}
}

func TestFrameClassifierDone(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: [DONE]\n\n"))
	if !c.SawMessageStop() {
		t.Error("SawMessageStop() = false, want true")
	}
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false, want true")
	}
	if rec.stopCount != 1 {
		t.Errorf("onMessageStop called %d times, want 1", rec.stopCount)
	}
}

func TestFrameClassifierUsefulResponsesSnapshots(t *testing.T) {
	tests := []struct {
		name, event, data string
		useful            bool
	}{
		{"completed assistant text", "response.output_item.done", `{"item":{"type":"message","content":[{"type":"output_text","text":"hello"}]}}`, true},
		{"completed content part", "response.content_part.done", `{"part":{"type":"output_text","text":"hello"}}`, true},
		{"completed full response snapshot", "response.completed", `{"response":{"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}}`, true},
		{"completed refusal", "response.output_item.done", `{"item":{"type":"message","content":[{"type":"refusal","refusal":"cannot help"}]}}`, true},
		{"completed standalone refusal", "response.refusal.done", `{"refusal":"cannot help"}`, true},
		{"completed audio transcript", "response.output_audio_transcript.done", `{"text":"spoken words"}`, true},
		{"audio data", "response.output_audio.done", `{"audio":"AQID"}`, true},
		{"completed function arguments", "response.function_call_arguments.done", `{"arguments":"{}"}`, true},
		{"completed MCP arguments", "response.mcp_call_arguments.done", `{"arguments":"{\"ok\":true}"}`, true},
		{"completed named tool", "response.output_item.done", `{"item":{"type":"function_call","name":"edit_file","arguments":""}}`, true},
		{"empty message", "response.output_item.done", `{"item":{"type":"message","content":[]}}`, false},
		{"empty tool arguments", "response.function_call_arguments.done", `{"arguments":""}`, false},
		{"reasoning only", "response.reasoning_text.done", `{"text":"hidden"}`, false},
		{"metadata only", "response.created", `{"response":{"id":"r1"}}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewFrameClassifier(nil, nil)
			c.Analyze([]byte("event: " + tt.event + "\ndata: " + tt.data + "\n\n"))
			if c.usefulOutput != tt.useful {
				t.Fatalf("usefulOutput = %v, want %v", c.usefulOutput, tt.useful)
			}
		})
	}
}

func TestFrameClassifierPingIsNoise(t *testing.T) {
	c, _ := newTestClassifier(t)
	c.Analyze([]byte("event: ping\ndata: null\n\n"))
	if c.SawDataEvent() {
		t.Error("SawDataEvent() = true for event: ping, want false")
	}
	if c.SawMessageStop() {
		t.Error("SawMessageStop() = true for ping, want false")
	}
}

func TestFrameClassifierPingMixedBlockStillNoise(t *testing.T) {
	// A block containing event: ping is noise even when it has other lines.
	c, _ := newTestClassifier(t)
	c.Analyze([]byte("event: ping\ndata: {\"x\":1}\n\n"))
	if c.SawDataEvent() {
		t.Error("SawDataEvent() = true for a ping-containing block, want false")
	}
}

func TestFrameClassifierCommentOnlyIsNoise(t *testing.T) {
	c, _ := newTestClassifier(t)
	c.Analyze([]byte(": keepalive tick\n\n"))
	if c.SawDataEvent() {
		t.Error("SawDataEvent() = true for comment-only block, want false")
	}
	if c.SawMessageStop() {
		t.Error("SawMessageStop() = true for comment-only block, want false")
	}
}

func TestFrameClassifierRealDataIsData(t *testing.T) {
	c, _ := newTestClassifier(t)
	c.Analyze([]byte("data: {\"type\":\"content_block_delta\"}\n\n"))
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false for a real data block, want true")
	}
}

func TestFrameClassifierBlockSplitAcrossCalls(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("event: mess"))
	if c.SawMessageStop() {
		t.Error("SawMessageStop() true before the block completed")
	}
	c.Analyze([]byte("age_stop\n\ndata: {}"))
	if !c.SawMessageStop() {
		t.Error("SawMessageStop() = false after the marker completed across calls")
	}
	if rec.stopCount != 1 {
		t.Errorf("onMessageStop called %d times, want 1", rec.stopCount)
	}
}

func TestFrameClassifierCRLFNormalization(t *testing.T) {
	c, _ := newTestClassifier(t)
	c.Analyze([]byte("data: [DONE]\r\n\r\n"))
	if !c.SawMessageStop() {
		t.Error("SawMessageStop() = false for CRLF-terminated frame, want true")
	}
	// Lone \r is also a line break (second replace in the Node regex chain).
	c2, _ := newTestClassifier(t)
	c2.Analyze([]byte("data: [DONE]\r\r"))
	if !c2.SawMessageStop() {
		t.Error("SawMessageStop() = false for \\r-terminated frame, want true")
	}
}

func TestFrameClassifierFlushPartialCarry(t *testing.T) {
	c, _ := newTestClassifier(t)
	c.Analyze([]byte("data: hello")) // no trailing blank line yet
	if c.SawDataEvent() {
		t.Error("SawDataEvent() = true before Flush")
	}
	c.Flush()
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false after Flush of partial block, want true")
	}
	if c.SawMessageStop() {
		t.Error("SawMessageStop() = true for a non-terminal partial")
	}
}

func TestFrameClassifierFlushPartialTerminal(t *testing.T) {
	// A complete terminal frame missing only its trailing blank line is
	// classified by Flush.
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("event: message_stop"))
	if c.SawMessageStop() {
		t.Error("SawMessageStop() = true before Flush")
	}
	c.Flush()
	if !c.SawMessageStop() {
		t.Error("SawMessageStop() = false after Flush of partial terminal, want true")
	}
	if rec.stopCount != 1 {
		t.Errorf("onMessageStop called %d times, want 1", rec.stopCount)
	}
}

func TestFrameClassifierFlushTruncatedTerminalIsNotTerminal(t *testing.T) {
	// A genuinely truncated marker (missing a character) is never terminal,
	// exactly as Node's exact-value compare behaves.
	c, _ := newTestClassifier(t)
	c.Analyze([]byte("event: message_sto"))
	c.Flush()
	if c.SawMessageStop() {
		t.Error("SawMessageStop() = true for truncated marker, want false")
	}
}

func TestFrameClassifierFlushNoCarry(t *testing.T) {
	c, _ := newTestClassifier(t)
	c.Flush() // no-op
	if c.SawDataEvent() || c.SawMessageStop() {
		t.Error("Flush with no carry must not classify anything")
	}
}

func TestFrameClassifierTokenUsageOpenAI(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"))
	if len(rec.logs) != 1 {
		t.Fatalf("got %d log lines, want 1: %v", len(rec.logs), rec.logs)
	}
	if rec.logs[0] != "TOKEN USAGE: input_tokens=10, output_tokens=5" {
		t.Errorf("log = %q", rec.logs[0])
	}
}

func TestFrameClassifierTokenUsageAnthropic(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: {\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"))
	if len(rec.logs) != 1 || rec.logs[0] != "TOKEN USAGE: input_tokens=1, output_tokens=2" {
		t.Errorf("logs = %v, want [TOKEN USAGE: input_tokens=1, output_tokens=2]", rec.logs)
	}
}

func TestFrameClassifierTokenUsagePrecedence(t *testing.T) {
	// message.usage.input_tokens wins over usage.prompt_tokens.
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: {\"message\":{\"usage\":{\"input_tokens\":7}},\"usage\":{\"prompt_tokens\":99}}\n\n"))
	if len(rec.logs) != 1 || rec.logs[0] != "TOKEN USAGE: input_tokens=7, output_tokens=N/A" {
		t.Errorf("logs = %v", rec.logs)
	}
}

func TestFrameClassifierTokenUsageOneSided(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: {\"usage\":{\"completion_tokens\":3}}\n\n"))
	if len(rec.logs) != 1 || rec.logs[0] != "TOKEN USAGE: input_tokens=N/A, output_tokens=3" {
		t.Errorf("logs = %v", rec.logs)
	}
}

func TestFrameClassifierTokenUsageAbsent(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hi\"}}\n\n"))
	if len(rec.logs) != 0 {
		t.Errorf("logs = %v, want none", rec.logs)
	}
}

func TestFrameClassifierTokenUsageInvalidJSON(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: not-json\n\n"))
	if len(rec.logs) != 0 {
		t.Errorf("logs = %v, want none", rec.logs)
	}
	// But the block still counts as a data event.
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false for a data block with invalid JSON")
	}
}

func TestFrameClassifierTokenUsageNullTokens(t *testing.T) {
	// null values are treated as absent (JS nullish coalescing).
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("data: {\"usage\":{\"prompt_tokens\":null,\"input_tokens\":4}}\n\n"))
	if len(rec.logs) != 1 || rec.logs[0] != "TOKEN USAGE: input_tokens=4, output_tokens=N/A" {
		t.Errorf("logs = %v", rec.logs)
	}
}

func TestFrameClassifierMultipleBlocksOneCall(t *testing.T) {
	c, rec := newTestClassifier(t)
	c.Analyze([]byte("event: ping\n\n: comment\n\n" +
		"event: message_stop\n\ndata: [DONE]\n\n"))
	if !c.SawMessageStop() {
		t.Error("SawMessageStop() = false, want true")
	}
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false, want true (message_stop/[DONE] blocks)")
	}
	if rec.stopCount != 2 {
		t.Errorf("onMessageStop called %d times, want 2", rec.stopCount)
	}
}

func TestFrameClassifierNilCallbacks(t *testing.T) {
	c := NewFrameClassifier(nil, nil)
	c.Analyze([]byte("event: message_stop\n\ndata: {\"usage\":{\"prompt_tokens\":1}}\n\n"))
	if !c.SawMessageStop() {
		t.Error("SawMessageStop() = false, want true")
	}
}

func TestFrameClassifierEmptyInput(t *testing.T) {
	c, _ := newTestClassifier(t)
	c.Analyze(nil)
	c.Analyze([]byte(""))
	if c.SawDataEvent() || c.SawMessageStop() {
		t.Error("empty input must not classify anything")
	}
}

func TestFrameClassifierBlockWithOnlyEventLineCountsAsData(t *testing.T) {
	// A bare `event: message_stop` line (no data:) is still a field line.
	c, _ := newTestClassifier(t)
	c.Analyze([]byte("event: message_stop\n\n"))
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false, want true")
	}
}

// Sanity check: partial-frame carry must be retained across analyzes.
func TestFrameClassifierCarryAcrossManyCalls(t *testing.T) {
	c, _ := newTestClassifier(t)
	for _, piece := range strings.Split("data: {\"usage\":{\"prompt_tokens\":1}}\n\nrest", "") {
		c.Analyze([]byte(piece))
	}
	if !c.SawDataEvent() {
		t.Error("SawDataEvent() = false after byte-at-a-time feeding")
	}
	c.Flush()
	if len(c.carry) != 0 {
		t.Errorf("carry not drained after Flush: %q", c.carry)
	}
}

func TestFrameClassifierResponsesCompletedAndUsage(t *testing.T) {
	t.Run("data response.completed sets SawMessageStop and logs response.usage", func(t *testing.T) {
		c, rec := newTestClassifier(t)
		c.Analyze([]byte("data: {\"type\":\"response.created\"}\n\n"))
		if c.SawOutput() {
			t.Error("response.created should not mark SawOutput")
		}
		if c.SawMessageStop() {
			t.Error("response.created should not mark SawMessageStop")
		}

		c.Analyze([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":120,\"output_tokens\":45}}}\n\n"))
		if !c.SawOutput() {
			t.Error("response.completed should mark SawOutput")
		}
		if !c.SawMessageStop() {
			t.Error("response.completed should mark SawMessageStop")
		}
		if rec.stopCount != 1 {
			t.Errorf("onMessageStop called %d times, want 1", rec.stopCount)
		}
		if len(rec.logs) != 1 || rec.logs[0] != "TOKEN USAGE: input_tokens=120, output_tokens=45" {
			t.Errorf("logs = %v, want [TOKEN USAGE: input_tokens=120, output_tokens=45]", rec.logs)
		}
	})

	t.Run("event response.completed sets SawMessageStop", func(t *testing.T) {
		c, rec := newTestClassifier(t)
		c.Analyze([]byte("event: response.completed\ndata: {}\n\n"))
		if !c.SawMessageStop() {
			t.Error("event: response.completed should mark SawMessageStop")
		}
		if rec.stopCount != 1 {
			t.Errorf("onMessageStop called %d times, want 1", rec.stopCount)
		}
	})
}

func TestFrameClassifierCumulativeUsageNoDoubleCount(t *testing.T) {
	t.Run("anthropic message_start plus message_delta uses high-water mark", func(t *testing.T) {
		c, _ := newTestClassifier(t)
		c.Analyze([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":25,\"output_tokens\":1,\"cache_read_input_tokens\":200,\"cache_creation_input_tokens\":50}}}\n\n"))
		c.Analyze([]byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42,\"cache_read_input_tokens\":200}}\n\n"))
		u := c.Usage()
		if u.Input != 25 || u.Output != 42 || u.CacheRead != 200 || u.CacheWrite != 50 {
			t.Errorf("Usage() = %+v, want {Input:25 Output:42 CacheRead:200 CacheWrite:50}", u)
		}
	})

	t.Run("responses in_progress plus completed does not double count", func(t *testing.T) {
		c, _ := newTestClassifier(t)
		c.Analyze([]byte("data: {\"type\":\"response.in_progress\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":5,\"input_tokens_details\":{\"cached_tokens\":80},\"output_tokens_details\":{\"reasoning_tokens\":10}}}}\n\n"))
		c.Analyze([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":45,\"input_tokens_details\":{\"cached_tokens\":80},\"output_tokens_details\":{\"reasoning_tokens\":20}}}}\n\n"))
		u := c.Usage()
		if u.Input != 100 || u.Output != 45 || u.CacheRead != 80 || u.Reasoning != 20 {
			t.Errorf("Usage() = %+v, want {Input:100 Output:45 CacheRead:80 Reasoning:20}", u)
		}
	})
}

func TestFrameClassifierSawReasoning(t *testing.T) {
	cases := []struct {
		name  string
		frame string
		want  bool
	}{
		{"openai reasoning_content", "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hmm\"}}]}\n\n", true},
		{"openai reasoning", "data: {\"choices\":[{\"delta\":{\"reasoning\":\"hmm\"}}]}\n\n", true},
		{"anthropic thinking_delta", "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hmm\"}}\n\n", true},
		{"anthropic content_block thinking", "data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"thinking\"}}\n\n", true},
		{"responses reasoning event", "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"hmm\"}\n\n", true},
		{"normal text delta", "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestClassifier(t)
			c.Analyze([]byte(tc.frame))
			if got := c.SawReasoning(); got != tc.want {
				t.Errorf("SawReasoning() = %v, want %v", got, tc.want)
			}
		})
	}
}
