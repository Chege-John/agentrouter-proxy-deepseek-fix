package proxy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestResponsesFilterTerminalBoundaries(t *testing.T) {
	const open = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<think>secret\"}\n\n"
	const completion = "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":7}}}\n\n"
	const done = "data: [DONE]\n\n"
	const snapshot = "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":7},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"<think>secret\"}]}]}}\n\n"
	for _, wire := range []string{open + completion + done, snapshot + done, open + done} {
		var baseline string
		for split := 0; split < len(wire); split++ {
			body := &fakeBody{}
			if split > 0 {
				body.push(wire[:split])
			}
			body.push(wire[split:])
			body.end()
			got := runPump(t, body, Options{IsSSE: true, Format: StreamOpenAI, Responses: true, StripThinkingTags: true, RetryOnZeroOutput: true})
			if split == 0 {
				baseline = got.out
			}
			if got.out != baseline || got.res.StatusCode != 502 || got.res.CanRetry || got.res.Error != "upstream_ended_mid_frame" ||
				strings.Contains(got.out, "secret") || strings.Contains(got.out, "[DONE]") || strings.Contains(got.out, "response.completed") ||
				strings.Count(got.out, "event: error") != 1 || (wire != open+done && got.res.TokensOut != 7) {
				t.Fatalf("split=%d result=%+v output=%q", split, got.res, got.out)
			}
		}
	}
}

func TestWithheldResponsesTerminalDoesNotCountAsDeliveredOutput(t *testing.T) {
	const lifecycle = "data: {\"type\":\"response.created\"}\n\n"
	const terminal = "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":7},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"<think>secret\"}]}]}}\n\n"
	for _, separate := range []bool{false, true} {
		body := &fakeBody{}
		if separate {
			body.push(lifecycle)
			body.push(terminal)
		} else {
			body.push(lifecycle + terminal)
		}
		body.end()
		got := runPump(t, body, Options{IsSSE: true, Responses: true, Format: StreamOpenAI, StripThinkingTags: true})
		if got.res.Error != "upstream_ended_mid_frame" || got.res.FirstOutputMs != nil || got.res.Interrupted || got.res.TokensOut != 7 {
			t.Fatalf("separate=%v hidden terminal affected delivery metrics: %+v", separate, got.res)
		}
	}
}

func TestResponsesAddedSnapshots(t *testing.T) {
	for _, event := range []string{
		`{"type":"response.output_item.added","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"<think>secret</think>"}]}}`,
		`{"type":"response.output_item.added","item":{"type":"message","content":[{"type":"output_text","text":"<think>secret</think>"}]}}`,
		`{"type":"response.content_part.added","part":{"type":"output_text","text":"<think>secret</think>"}}`,
	} {
		for _, visible := range []string{"", "answer"} {
			wire := "data: " + strings.Replace(event, "</think>", "</think>"+visible, 1) + "\r\n\r\ndata: [DONE]\n\n"
			for split := 0; split < len(wire); split++ {
				body := &fakeBody{}
				if split > 0 {
					body.push(wire[:split])
				}
				body.push(wire[split:])
				body.end()
				got := runPump(t, body, Options{IsSSE: true, Responses: true, Format: StreamOpenAI, StripThinkingTags: true, RetryOnZeroOutput: true})
				if strings.Contains(got.out, "secret") || (got.res.FirstOutputMs != nil) != (visible != "") || got.res.CanRetry ||
					(visible != "" && (got.res.Error != "" || !strings.Contains(got.out, "answer"))) {
					t.Fatalf("split=%d visible=%q result=%+v wire=%q", split, visible, got.res, got.out)
				}
			}
		}
	}
	for _, item := range []string{
		`{"type":"message","role":"user","content":[{"type":"output_text","text":"<think>literal</think>"}]}`,
		`{"type":"function_call","arguments":"<think>literal</think>"}`,
	} {
		wire := "event: response.output_item.added\ndata: " + `{"item":` + item + "}\n\n"
		if got := string(stripChatTextFrames([]byte(wire), &textFilters{})); got != wire {
			t.Fatalf("modified %q", got)
		}
	}
}

func TestResponsesSnapshotMissingRole(t *testing.T) {
	const item = `{"type":"message","content":[{"type":"output_text","text":"<think>secret</think>answer"}]}`
	for _, event := range []string{
		`{"type":"response.output_item.done","item":` + item + `}`,
		`{"type":"response.completed","response":{"output":[` + item + `]}}`,
	} {
		for _, open := range []bool{true, false} {
			payload := event
			if open {
				payload = strings.Replace(event, "</think>answer", "", 1)
			}
			body := &fakeBody{}
			body.push("data: " + payload + "\n\ndata: [DONE]\n\n")
			body.end()
			got := runPump(t, body, Options{IsSSE: true, Responses: true, Format: StreamOpenAI, StripThinkingTags: true, RetryOnZeroOutput: true})
			if strings.Contains(got.out, "secret") || got.res.CanRetry || (got.res.FirstOutputMs != nil) == open ||
				(open && got.res.Error != "upstream_ended_mid_frame") || (!open && (got.res.Error != "" || !strings.Contains(got.out, "answer"))) {
				t.Fatalf("open=%v result=%+v wire=%q", open, got.res, got.out)
			}
		}
	}
	const user = `{"type":"message","role":"user","content":[{"type":"output_text","text":"<think>literal</think>"}]}`
	const tool = `{"type":"function_call","arguments":"<think>literal</think>"}`
	for _, raw := range []string{user, tool} {
		wire := "data: " + `{"type":"response.completed","response":{"output":[` + raw + `]}}` + "\n\n"
		body := &fakeBody{}
		body.push(wire)
		body.end()
		got := runPump(t, body, Options{IsSSE: true, Responses: true, Format: StreamOpenAI, StripThinkingTags: true})
		if got.out != wire || (raw == user && got.res.FirstOutputMs != nil) {
			t.Fatalf("result=%+v wire=%q", got.res, got.out)
		}
	}
}

func TestResponsesFilterTailBeforeFailure(t *testing.T) {
	for _, kind := range []string{"response.incomplete", "response.failed", "response.cancelled", "response.canceled", "error"} {
		for _, terminal := range []string{"event: " + kind + "\ndata: {}\n\n", "data: {\"type\":\"" + kind + "\"}\n\n", "event: " + kind + "\n\n"} {
			body := &fakeBody{}
			body.push("data: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"delta\":\"x <\"}\n\n")
			body.push(terminal)
			body.end()
			got := runPump(t, body, Options{IsSSE: true, Format: StreamOpenAI, Responses: true, StripThinkingTags: true})
			if got.res.Error != kind || !strings.HasSuffix(got.out, terminal) || strings.Count(got.out, "\"delta\":\"\\u003c\"") != 1 {
				t.Fatalf("terminal=%q result=%+v output=%q", terminal, got.res, got.out)
			}
		}
	}
}

func TestThinkFilterResponsesLifecycle(t *testing.T) {
	wire := "event: response.output_text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"<think>secret</think>x <\"}\n\n" +
		"data: {\"type\":\"response.output_text.done\",\"item_id\":\"m1\",\"text\":\"<think>secret</think>x <\"}\n\n" +
		"data: {\"type\":\"response.content_part.done\",\"item_id\":\"m1\",\"part\":{\"type\":\"output_text\",\"text\":\"<think>secret</think>x <\"}}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"<think>secret</think>x <\"}]}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"<think>secret</think>x <\"}]},{\"type\":\"function_call\",\"arguments\":\"<think>literal</think>\"}],\"usage\":{\"output_tokens\":7}}}\n\n"
	body := &fakeBody{}
	body.push(wire)
	body.end()
	got := runPump(t, body, Options{IsSSE: true, Format: StreamOpenAI, Responses: true, StripThinkingTags: true})
	tail := strings.Index(got.out, "\"delta\":\"\\u003c\"")
	done := strings.Index(got.out, "response.output_text.done")
	if got.res.Error != "" || got.res.TokensOut != 7 || strings.Contains(got.out, "secret") ||
		!strings.Contains(got.out, "literal") || tail < 0 || done <= tail ||
		strings.Count(got.out, "\"text\":\"x \\u003c\"") != 4 {
		t.Fatalf("result=%+v output=%q", got.res, got.out)
	}
}

func TestThinkFilterRejectsCompletedOpenSpan(t *testing.T) {
	for _, terminal := range []string{
		"data: {\"type\":\"response.completed\"}\n\n",
		"event: response.completed\ndata: {}\n\n",
	} {
		body := &fakeBody{}
		body.push("data: {\"type\":\"response.output_text.delta\",\"delta\":\"<think>secret\"}\n\n")
		body.push(terminal)
		body.end()
		got := runPump(t, body, Options{IsSSE: true, Format: StreamOpenAI, Responses: true, StripThinkingTags: true})
		if got.res.StatusCode != 502 || got.res.Error != "upstream_ended_mid_frame" || got.res.CanRetry ||
			strings.Contains(got.out, "secret") || strings.Contains(got.out, "response.completed") ||
			!strings.Contains(got.out, "event: error") {
			t.Fatalf("result=%+v output=%q", got.res, got.out)
		}
	}
}

func TestThinkFilterMixedLineEndings(t *testing.T) {
	for _, end := range []string{"\r\n\r\n", "\r\r", "\r\n\r", "\n\r\n", "\r\n\n", "\n\r"} {
		wire := "id: first\rdata: {\"choices\":[\ndata: {\"delta\":{\"content\":\"<think>secret</think>visible\"}}]}" + end +
			"data: [DONE]\n\n"
		body := &fakeBody{}
		for i := range len(wire) {
			body.push(wire[i : i+1])
		}
		body.end()
		got := runPump(t, body, Options{IsSSE: true, Format: StreamOpenAI, StripThinkingTags: true})
		if got.res.Error != "" || !strings.Contains(got.out, "\"visible\"") ||
			strings.Contains(got.out, "secret") || !strings.Contains(got.out, "id: first") {
			t.Fatalf("delimiter %q result=%+v output=%q", end, got.res, got.out)
		}
	}
}

func TestThinkFilterEventRegressions(t *testing.T) {
	for _, tc := range []struct {
		name, wire, want, excluded string
		responses                  bool
	}{
		{"literal prefix", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x <\"}}]}\n\ndata: [DONE]\n\n", `\u003c`, "", false},
		{"choices", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"<think>secret\"}},{\"index\":1,\"delta\":{\"content\":\"keep\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"</think>done\"}}]}\n\ndata: [DONE]\n\n", "keep", "secret", false},
		{"multiline", "data: {\"choices\":[\ndata: {\"delta\":{\"content\":\"<think>secret</think>visible\"}}]}\n\ndata: [DONE]\n\n", "visible", "secret", false},
		{"responses", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<think>secret</think>visible\"}\n\ndata: {\"type\":\"response.completed\"}\n\n", "visible", "secret", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBody{}
			b.push(tc.wire)
			b.end()
			got := runPump(t, b, Options{IsSSE: true, Format: StreamOpenAI, Responses: tc.responses, StripThinkingTags: true})
			if got.res.Error != "" || !strings.Contains(got.out, tc.want) || (tc.excluded != "" && strings.Contains(got.out, tc.excluded)) {
				t.Fatalf("result=%+v output=%q", got.res, got.out)
			}
			for _, event := range strings.Split(got.out, "\n\n") {
				if strings.HasPrefix(event, "data: ") && event != "data: [DONE]" && !json.Valid([]byte(strings.TrimPrefix(event, "data: "))) {
					t.Fatalf("invalid event %q", event)
				}
			}
		})
	}
}
