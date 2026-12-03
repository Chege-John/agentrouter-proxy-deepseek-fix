package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func intPtr(v int) *int { return &v }

// sameSummary compares two summaries value-wise (the *int fields would compare
// by address with `!=`).
func sameSummary(a, b RequestSummary) bool {
	if a.Method != b.Method || a.Path != b.Path || a.BodyBytes != b.BodyBytes ||
		a.ParseOK != b.ParseOK || a.Model != b.Model || a.Stream != b.Stream {
		return false
	}
	switch {
	case a.MaxTokens == nil && b.MaxTokens == nil:
	case a.MaxTokens == nil || b.MaxTokens == nil:
		return false
	case *a.MaxTokens != *b.MaxTokens:
		return false
	}
	switch {
	case a.MessageCount == nil && b.MessageCount == nil:
	case a.MessageCount == nil || b.MessageCount == nil:
		return false
	case *a.MessageCount != *b.MessageCount:
		return false
	}
	return true
}

func TestSummarizeRequest(t *testing.T) {
	fullBody := `{"model":"gpt-5.6-sol","stream":true,"max_tokens":100,"messages":[{"a":1},{"b":2}]}`
	cases := []struct {
		name string
		raw  string
		path string
		meth string
		want RequestSummary
	}{
		{
			name: "full summary",
			raw:  fullBody,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{
				Method: "POST", Path: "/v1/messages", BodyBytes: len(fullBody),
				ParseOK: true, Model: "gpt-5.6-sol", Stream: true,
				MaxTokens: intPtr(100), MessageCount: intPtr(2),
			},
		},
		{
			name: "stream false is false",
			raw:  `{"stream":false}`,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/v1/messages",
				BodyBytes: len(`{"stream":false}`), ParseOK: true, Stream: false},
		},
		{
			name: "string stream value is not true",
			raw:  `{"stream":"true"}`,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/v1/messages",
				BodyBytes: len(`{"stream":"true"}`), ParseOK: true, Stream: false},
		},
		{
			name: "absent fields stay nil",
			raw:  `{}`,
			path: "/v1/chat/completions",
			meth: "GET",
			want: RequestSummary{Method: "GET", Path: "/v1/chat/completions",
				BodyBytes: 2, ParseOK: true},
		},
		{
			name: "non-string model ignored",
			raw:  `{"model":42}`,
			path: "/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/messages",
				BodyBytes: len(`{"model":42}`), ParseOK: true},
		},
		{
			name: "non-number max_tokens ignored",
			raw:  `{"max_tokens":"100"}`,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/v1/messages",
				BodyBytes: len(`{"max_tokens":"100"}`), ParseOK: true},
		},
		{
			name: "non-array messages ignored",
			raw:  `{"messages":"oops"}`,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/v1/messages",
				BodyBytes: len(`{"messages":"oops"}`), ParseOK: true},
		},
		{
			name: "responses API uses max_output_tokens and input",
			raw:  `{"model":"gpt-5","stream":true,"max_output_tokens":4096,"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"}]}`,
			path: "/v1/responses",
			meth: "POST",
			want: RequestSummary{
				Method: "POST", Path: "/v1/responses",
				BodyBytes: len(`{"model":"gpt-5","stream":true,"max_output_tokens":4096,"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"}]}`),
				ParseOK:   true, Model: "gpt-5", Stream: true,
				MaxTokens: intPtr(4096), MessageCount: intPtr(2),
			},
		},
		{
			name: "invalid JSON not parsed",
			raw:  `{not json`,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/v1/messages",
				BodyBytes: len(`{not json`), ParseOK: false},
		},
		{
			name: "empty body not parsed",
			raw:  ``,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/v1/messages",
				BodyBytes: 0, ParseOK: false},
		},
		{
			name: "max_tokens zero is a value",
			raw:  `{"max_tokens":0}`,
			path: "/v1/messages",
			meth: "POST",
			want: RequestSummary{Method: "POST", Path: "/v1/messages",
				BodyBytes: len(`{"max_tokens":0}`), ParseOK: true, MaxTokens: intPtr(0)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SummarizeRequest([]byte(tc.raw), tc.path, tc.meth)
			if !sameSummary(got, tc.want) {
				t.Errorf("SummarizeRequest(%q, %q, %q) = %+v, want %+v",
					tc.raw, tc.path, tc.meth, got, tc.want)
			}
		})
	}
}

func TestResponseHasEmptyOutput(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"anthropic empty content array", 200, `{"content":[]}`, true},
		{"anthropic all-empty text parts", 200, `{"content":[{"type":"text","text":""}]}`, true},
		{"anthropic thinking only", 200, `{"content":[{"type":"thinking","text":"secret"}]}`, true},
		{"anthropic mixed thinking and empty text", 200, `{"content":[{"type":"thinking","text":"x"},{"type":"text","text":""}]}`, true},
		{"anthropic non-empty text", 200, `{"content":[{"type":"text","text":"hi"}]}`, false},
		{"anthropic empty text plus non-empty text", 200, `{"content":[{"type":"text","text":""},{"type":"text","text":"x"}]}`, false},
		{"anthropic null part passes", 200, `{"content":[null,{"type":"text","text":""}]}`, true},
		{"anthropic primitive part passes", 200, `{"content":[42,{"type":"text","text":""}]}`, true},
		{"anthropic missing text is empty", 200, `{"content":[{"type":"text"}]}`, true},
		{"openai empty content", 200, `{"choices":[{"message":{"content":""}}]}`, true},
		{"openai non-empty content", 200, `{"choices":[{"message":{"content":"hi"}}]}`, false},
		{"openai no choices", 200, `{}`, false},
		{"openai empty choices", 200, `{"choices":[]}`, false},
		{"openai message missing", 200, `{"choices":[{}]}`, false},
		{"openai content missing", 200, `{"choices":[{"message":{}}]}`, false},
		{"non-200 status", 201, `{"content":[]}`, false},
		{"empty body", 200, ``, false},
		{"unparseable body", 200, `not json`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResponseHasEmptyOutput(tc.status, []byte(tc.body)); got != tc.want {
				t.Errorf("ResponseHasEmptyOutput(%d, %q) = %v, want %v",
					tc.status, tc.body, got, tc.want)
			}
		})
	}
}

// asMap re-parses an InjectPrompt result so assertions are order-independent
// (Go marshals maps with sorted keys; Node preserves insertion order).
func asMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("InjectPrompt returned invalid JSON %q: %v", raw, err)
	}
	return m
}

func TestInjectPrompt(t *testing.T) {
	const prompt = "You are a helpful assistant."

	t.Run("empty prompt returns original bytes", func(t *testing.T) {
		raw := []byte(`{"model":"x"}`)
		if got := InjectPrompt(raw, "/v1/messages", ""); string(got) != string(raw) {
			t.Errorf("got %q, want %q", got, raw)
		}
	})
	t.Run("empty body returns original bytes", func(t *testing.T) {
		if got := InjectPrompt(nil, "/v1/messages", prompt); got != nil {
			t.Errorf("got %q, want nil", got)
		}
	})
	t.Run("invalid JSON passes through unchanged", func(t *testing.T) {
		raw := []byte(`{not json`)
		if got := InjectPrompt(raw, "/v1/messages", prompt); string(got) != string(raw) {
			t.Errorf("got %q, want %q", got, raw)
		}
	})
	t.Run("null body passes through unchanged", func(t *testing.T) {
		raw := []byte(`null`)
		if got := InjectPrompt(raw, "/v1/messages", prompt); string(got) != string(raw) {
			t.Errorf("got %q, want %q", got, raw)
		}
	})

	t.Run("anthropic string system is prefixed", func(t *testing.T) {
		got := asMap(t, InjectPrompt([]byte(`{"system":"Be concise.","model":"x"}`), "/v1/messages", prompt))
		want := prompt + "\n\n" + "Be concise."
		if s, _ := got["system"].(string); s != want {
			t.Errorf("system = %q, want %q", s, want)
		}
	})
	t.Run("anthropic array system gets text part unshifted", func(t *testing.T) {
		got := asMap(t, InjectPrompt([]byte(`{"system":[{"type":"text","text":"old"}]}`), "/v1/messages", prompt))
		sys, ok := got["system"].([]any)
		if !ok || len(sys) != 2 {
			t.Fatalf("system = %v, want 2-element array", got["system"])
		}
		first, ok := sys[0].(map[string]any)
		if !ok || first["type"] != "text" || first["text"] != prompt {
			t.Errorf("first system part = %v, want {type:text text:%q}", sys[0], prompt)
		}
	})
	t.Run("anthropic absent system is created", func(t *testing.T) {
		got := asMap(t, InjectPrompt([]byte(`{"model":"x"}`), "/v1/messages", prompt))
		sys, ok := got["system"].([]any)
		if !ok || len(sys) != 1 {
			t.Fatalf("system = %v, want 1-element array", got["system"])
		}
		first, ok := sys[0].(map[string]any)
		if !ok || first["type"] != "text" || first["text"] != prompt {
			t.Errorf("system part = %v, want {type:text text:%q}", sys[0], prompt)
		}
	})
	t.Run("anthropic null system is created", func(t *testing.T) {
		got := asMap(t, InjectPrompt([]byte(`{"system":null}`), "/v1/messages", prompt))
		if _, ok := got["system"].([]any); !ok {
			t.Errorf("system = %v, want array", got["system"])
		}
	})
	t.Run("chat messages get system message unshifted", func(t *testing.T) {
		got := asMap(t, InjectPrompt([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), "/v1/chat/completions", prompt))
		msgs, ok := got["messages"].([]any)
		if !ok || len(msgs) != 2 {
			t.Fatalf("messages = %v, want 2-element array", got["messages"])
		}
		first, ok := msgs[0].(map[string]any)
		if !ok || first["role"] != "system" || first["content"] != prompt {
			t.Errorf("first message = %v, want {role:system content:%q}", msgs[0], prompt)
		}
		if second, ok := msgs[1].(map[string]any); !ok || second["role"] != "user" {
			t.Errorf("second message = %v, want the original user message", msgs[1])
		}
	})
	t.Run("chat merges into existing leading string system message", func(t *testing.T) {
		got := asMap(t, InjectPrompt([]byte(`{"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}]}`), "/v1/chat/completions", prompt))
		msgs, ok := got["messages"].([]any)
		if !ok || len(msgs) != 2 {
			t.Fatalf("messages = %v, want 2-element array (merged)", got["messages"])
		}
		first := msgs[0].(map[string]any)
		if first["content"] != prompt+"\n\nBe brief." {
			t.Errorf("merged content = %q, want %q", first["content"], prompt+"\n\nBe brief.")
		}
	})
	t.Run("chat merges into existing leading array system message", func(t *testing.T) {
		got := asMap(t, InjectPrompt([]byte(`{"messages":[{"role":"system","content":[{"type":"text","text":"Be brief."}]},{"role":"user","content":"hi"}]}`), "/v1/chat/completions", prompt))
		msgs := got["messages"].([]any)
		if len(msgs) != 2 {
			t.Fatalf("messages len = %d, want 2", len(msgs))
		}
		parts := msgs[0].(map[string]any)["content"].([]any)
		if len(parts) != 2 || parts[0].(map[string]any)["text"] != prompt {
			t.Errorf("merged array content = %v", parts)
		}
	})
	t.Run("chat without messages array unchanged", func(t *testing.T) {
		raw := []byte(`{"model":"x"}`)
		got := asMap(t, InjectPrompt(raw, "/v1/chat/completions", prompt))
		if _, has := got["messages"]; has {
			t.Errorf("messages should be absent, got %v", got["messages"])
		}
	})
	t.Run("responses path returns original bytes untouched", func(t *testing.T) {
		raw := []byte(`{"z":1,"a":2,"input":[{"role":"user","content":"hi"}]}`)
		got := InjectPrompt(raw, "/v1/responses", prompt)
		if string(got) != string(raw) {
			t.Errorf("got %q, want exact original bytes %q", got, raw)
		}
	})
	t.Run("anthropic system untouched on chat path", func(t *testing.T) {
		raw := []byte(`{"system":"keep"}`)
		got := asMap(t, InjectPrompt(raw, "/v1/chat/completions", prompt))
		if s, _ := got["system"].(string); s != "keep" {
			t.Errorf("system = %q, want unchanged", s)
		}
	})
}

func TestSanitizeResponsesBody(t *testing.T) {
	t.Run("non-responses path untouched", func(t *testing.T) {
		raw := []byte(`{"store":true,"previous_response_id":"resp_1","include":["reasoning.encrypted_content"]}`)
		if got := SanitizeResponsesBody(raw, "/v1/chat/completions"); string(got) != string(raw) {
			t.Errorf("got %s, want unchanged", got)
		}
	})
	t.Run("empty or invalid JSON untouched", func(t *testing.T) {
		if got := SanitizeResponsesBody(nil, "/v1/responses"); got != nil {
			t.Errorf("got %q, want nil", got)
		}
		raw := []byte(`{not json`)
		if got := SanitizeResponsesBody(raw, "/v1/responses"); string(got) != string(raw) {
			t.Errorf("got %s, want unchanged", got)
		}
	})
	t.Run("sanitizes top-level fields and input items while preserving call_id", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"store": true,
			"include": ["reasoning.encrypted_content"],
			"previous_response_id": "resp_abc123",
			"reasoning": {"effort": "high", "summary": "auto"},
			"input": [
				{
					"type": "message",
					"id": "msg_1",
					"status": "completed",
					"role": "assistant",
					"content": [
						{"type": "output_text", "id": "txt_1", "text": "hello"},
						{"type": "input_text", "id": "txt_2", "text": "world"}
					]
				},
				{"type": "reasoning", "id": "rs_1", "encrypted_content": "enc_123", "summary": []},
				{"type": "function_call", "id": "fc_1", "status": "completed", "call_id": "call_99", "name": "do_work", "arguments": "{}"},
				{"type": "function_call_output", "id": "fco_1", "call_id": "call_99", "output": "ok", "encrypted_content": "enc_456"}
			]
		}`)
		got := asMap(t, SanitizeResponsesBody(raw, "/v1/responses"))
		if store, ok := got["store"].(bool); !ok || store != false {
			t.Errorf("store = %v, want false", got["store"])
		}
		if _, has := got["include"]; has {
			t.Errorf("include should be deleted, got %v", got["include"])
		}
		if _, has := got["previous_response_id"]; has {
			t.Errorf("previous_response_id should be deleted, got %v", got["previous_response_id"])
		}
		if _, has := got["reasoning"]; has {
			t.Errorf("reasoning with summary should be deleted, got %v", got["reasoning"])
		}
		input, ok := got["input"].([]any)
		if !ok || len(input) != 3 {
			t.Fatalf("input len = %d (ok=%v), want 3 (reasoning item removed)", len(input), ok)
		}
		for i, item := range input {
			m, _ := item.(map[string]any)
			if m["type"] == "reasoning" {
				t.Errorf("item %d has type reasoning, should be filtered out", i)
			}
			if _, has := m["id"]; has {
				t.Errorf("item %d still has id: %v", i, m["id"])
			}
			if _, has := m["encrypted_content"]; has {
				t.Errorf("item %d still has encrypted_content: %v", i, m["encrypted_content"])
			}
		}
		msg := input[0].(map[string]any)
		if _, has := msg["status"]; has {
			t.Errorf("message item should have status deleted, got %v", msg["status"])
		}
		contentBlocks, ok := msg["content"].([]any)
		if !ok || len(contentBlocks) != 2 {
			t.Fatalf("message content = %v, want 2 blocks", msg["content"])
		}
		for i, blk := range contentBlocks {
			bm := blk.(map[string]any)
			if _, has := bm["id"]; has {
				t.Errorf("content block %d still has id: %v", i, bm["id"])
			}
		}
		fc := input[1].(map[string]any)
		fco := input[2].(map[string]any)
		if fc["call_id"] != "call_99" || fco["call_id"] != "call_99" {
			t.Errorf("call_id was not preserved: fc=%v fco=%v", fc["call_id"], fco["call_id"])
		}
	})
	t.Run("deletes reasoning when thinking mode is off or effort is none", func(t *testing.T) {
		rawEffortHigh := []byte(`{"model":"gpt-5","reasoning":{"effort":"high"}}`)
		gotOff := asMap(t, SanitizeResponsesBody(rawEffortHigh, "/v1/responses", "off"))
		if _, has := gotOff["reasoning"]; has {
			t.Errorf("reasoning should be deleted when thinkingMode is off, got %v", gotOff["reasoning"])
		}
		gotAuto := asMap(t, SanitizeResponsesBody(rawEffortHigh, "/v1/responses", "auto"))
		if _, has := gotAuto["reasoning"]; !has {
			t.Error("reasoning with effort=high and no summary should be kept when thinkingMode is auto")
		}
		rawEffortNone := []byte(`{"model":"gpt-5","reasoning":{"effort":"none"}}`)
		gotNone := asMap(t, SanitizeResponsesBody(rawEffortNone, "/v1/responses", "auto"))
		if _, has := gotNone["reasoning"]; has {
			t.Errorf("reasoning with effort=none should be deleted, got %v", gotNone["reasoning"])
		}
	})
	t.Run("deterministic prompt_cache_key generation", func(t *testing.T) {
		req1 := []byte(`{
			"instructions": "System prompt for testing",
			"tools": [
				{"type": "function", "name": "bash"},
				{"type": "function", "function": {"name": "read_file"}}
			],
			"input": [
				{"type": "message", "role": "user", "content": "Help me refactor this Go code"}
			]
		}`)
		got1 := asMap(t, SanitizeResponsesBody(req1, "/v1/responses"))
		pck1, ok := got1["prompt_cache_key"].(string)
		if !ok || !strings.HasPrefix(pck1, "oc_") || len(pck1) != 3+16 {
			t.Fatalf("expected prompt_cache_key with format oc_<16hex>, got %q", pck1)
		}

		// Mid-session user-message compaction (first user message replaced by summary)
		// with same instructions + tools -> identical prompt_cache_key.
		reqCompacted := []byte(`{
			"instructions": "System prompt for testing",
			"tools": [
				{"type": "function", "name": "bash"},
				{"type": "function", "function": {"name": "read_file"}}
			],
			"input": [
				{"type": "message", "role": "user", "content": "[Compacted summary of earlier turns]"},
				{"type": "message", "role": "assistant", "content": "Continuing work"}
			]
		}`)
		gotCompacted := asMap(t, SanitizeResponsesBody(reqCompacted, "/v1/responses"))
		pckCompacted := gotCompacted["prompt_cache_key"].(string)
		if pck1 != pckCompacted {
			t.Errorf("prompt_cache_key changed after user-message compaction: got %q vs %q", pck1, pckCompacted)
		}

		// Different tools -> different prompt_cache_key.
		reqDiffTools := []byte(`{
			"instructions": "System prompt for testing",
			"tools": [
				{"type": "function", "name": "bash"}
			],
			"input": [
				{"type": "message", "role": "user", "content": "Help me refactor this Go code"}
			]
		}`)
		gotDiffTools := asMap(t, SanitizeResponsesBody(reqDiffTools, "/v1/responses"))
		pckDiffTools := gotDiffTools["prompt_cache_key"].(string)
		if pck1 == pckDiffTools {
			t.Errorf("prompt_cache_key collided across different tools: %q", pckDiffTools)
		}

		// Different instructions -> different prompt_cache_key.
		reqDiffInst := []byte(`{
			"instructions": "Different system prompt",
			"tools": [
				{"type": "function", "name": "bash"},
				{"type": "function", "function": {"name": "read_file"}}
			],
			"input": [
				{"type": "message", "role": "user", "content": "Help me refactor this Go code"}
			]
		}`)
		gotDiffInst := asMap(t, SanitizeResponsesBody(reqDiffInst, "/v1/responses"))
		pckDiffInst := gotDiffInst["prompt_cache_key"].(string)
		if pck1 == pckDiffInst {
			t.Errorf("prompt_cache_key collided across different instructions: %q", pckDiffInst)
		}

		// Pre-existing prompt_cache_key must not be overwritten.
		reqExisting := []byte(`{
			"prompt_cache_key": "custom_cache_key_123",
			"instructions": "System prompt",
			"input": [{"type": "message", "role": "user", "content": "Hi"}]
		}`)
		gotExisting := asMap(t, SanitizeResponsesBody(reqExisting, "/v1/responses"))
		if gotExisting["prompt_cache_key"] != "custom_cache_key_123" {
			t.Errorf("pre-existing prompt_cache_key was overwritten, got %v", gotExisting["prompt_cache_key"])
		}
	})
	t.Run("position-independent oversized function_call_output capping and prefix immutability", func(t *testing.T) {
		normalOutput := strings.Repeat("A", 10000)   // <= 48000, must never be compacted regardless of index
		boundaryOutput := strings.Repeat("B", 48000) // == 48000, must not be compacted
		oversizedOutput := strings.Repeat("H", 20000) + strings.Repeat("M", 20000) + strings.Repeat("T", 20000)
		largeUserMsg := strings.Repeat("U", 60000) // user message > 48000 must not be touched

		turn1 := map[string]any{
			"instructions": "sys",
			"input": []any{
				map[string]any{"type": "function_call_output", "call_id": "call_0", "output": normalOutput},
				map[string]any{"type": "function_call_output", "call_id": "call_1", "output": boundaryOutput},
				map[string]any{"type": "function_call_output", "call_id": "call_2", "output": oversizedOutput},
				map[string]any{"type": "message", "role": "user", "content": largeUserMsg},
			},
		}
		raw1, _ := json.Marshal(turn1)
		got1 := asMap(t, SanitizeResponsesBody(raw1, "/v1/responses"))
		in1 := got1["input"].([]any)
		if len(in1) != 4 {
			t.Fatalf("expected 4 items, got %d", len(in1))
		}

		if in1[0].(map[string]any)["output"] != normalOutput {
			t.Errorf("10KB tool output should not be compacted")
		}
		if in1[1].(map[string]any)["output"] != boundaryOutput {
			t.Errorf("48000-byte tool output should not be compacted")
		}
		out2 := in1[2].(map[string]any)["output"].(string)
		if !strings.Contains(out2, CappedToolOutputSeparator) {
			t.Errorf("60KB tool output was not capped on first turn: len=%d", len(out2))
		}
		if !strings.HasPrefix(out2, strings.Repeat("H", 20000)) {
			t.Error("capped tool output head mismatch (expected 20000 bytes)")
		}
		if !strings.HasSuffix(out2, strings.Repeat("T", 12000)) {
			t.Error("capped tool output tail mismatch (expected 12000 bytes)")
		}
		if in1[3].(map[string]any)["content"] != largeUserMsg {
			t.Error("user message > 48000 should not be altered")
		}

		// Append 10 more turns and verify every earlier item in input is byte-for-byte identical.
		items2 := append([]any{}, turn1["input"].([]any)...)
		for i := 0; i < 10; i++ {
			items2 = append(items2, map[string]any{"type": "message", "role": "assistant", "content": "turn"})
		}
		turn2 := map[string]any{"instructions": "sys", "input": items2}
		raw2, _ := json.Marshal(turn2)
		got2 := asMap(t, SanitizeResponsesBody(raw2, "/v1/responses"))
		in2 := got2["input"].([]any)
		if len(in2) != 14 {
			t.Fatalf("expected 14 items, got %d", len(in2))
		}
		for i := 0; i < 4; i++ {
			b1, _ := json.Marshal(in1[i])
			b2, _ := json.Marshal(in2[i])
			if !bytes.Equal(b1, b2) {
				t.Errorf("prefix item %d mutated after appending turns:\nbefore: %s\nafter:  %s", i, b1, b2)
			}
		}

		// Verify UTF-8 rune boundaries when capping multibyte strings (3-byte runes).
		utf8Oversized := strings.Repeat("世", 20000) // 60000 bytes
		rawUTF8, _ := json.Marshal(map[string]any{
			"input": []any{
				map[string]any{"type": "function_call_output", "call_id": "call_u", "output": utf8Oversized},
			},
		})
		gotUTF8 := asMap(t, SanitizeResponsesBody(rawUTF8, "/v1/responses"))
		outUTF8 := gotUTF8["input"].([]any)[0].(map[string]any)["output"].(string)
		if strings.ContainsRune(outUTF8, '\uFFFD') {
			t.Error("UTF-8 capping produced replacement character")
		}
		if !strings.Contains(outUTF8, CappedToolOutputSeparator) {
			t.Error("UTF-8 oversized output was not capped")
		}
	})
}

func TestEnsureStreamUsage(t *testing.T) {
	t.Run("streaming chat completions without stream_options injects include_usage", func(t *testing.T) {
		raw := []byte(`{"model":"deepseek-v4-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		got := asMap(t, EnsureStreamUsage(raw, "/v1/chat/completions"))
		so, ok := got["stream_options"].(map[string]any)
		if !ok || so["include_usage"] != true {
			t.Errorf("stream_options = %v, want {include_usage:true}", got["stream_options"])
		}
	})

	t.Run("streaming chat completions with null stream_options injects include_usage", func(t *testing.T) {
		raw := []byte(`{"model":"deepseek-v4-flash","stream":true,"stream_options":null}`)
		got := asMap(t, EnsureStreamUsage(raw, "/v1/chat/completions"))
		so, ok := got["stream_options"].(map[string]any)
		if !ok || so["include_usage"] != true {
			t.Errorf("stream_options = %v, want {include_usage:true}", got["stream_options"])
		}
	})

	t.Run("existing stream_options left untouched", func(t *testing.T) {
		raw := []byte(`{"model":"deepseek-v4-flash","stream":true,"stream_options":{"include_usage":false}}`)
		if got := EnsureStreamUsage(raw, "/v1/chat/completions"); string(got) != string(raw) {
			t.Errorf("got %s, want untouched %s", got, raw)
		}
	})

	t.Run("non-streaming chat completions left untouched", func(t *testing.T) {
		raw := []byte(`{"model":"deepseek-v4-flash","stream":false}`)
		if got := EnsureStreamUsage(raw, "/v1/chat/completions"); string(got) != string(raw) {
			t.Errorf("got %s, want untouched %s", got, raw)
		}
	})

	t.Run("non-chat paths left untouched", func(t *testing.T) {
		raw := []byte(`{"model":"claude-opus-5","stream":true}`)
		for _, p := range []string{"/v1/messages", "/v1/responses"} {
			if got := EnsureStreamUsage(raw, p); string(got) != string(raw) {
				t.Errorf("%s: got %s, want untouched", p, got)
			}
		}
	})

	t.Run("empty or invalid json left untouched", func(t *testing.T) {
		if got := EnsureStreamUsage(nil, "/v1/chat/completions"); got != nil {
			t.Errorf("got %v, want nil", got)
		}
		raw := []byte(`{bad`)
		if got := EnsureStreamUsage(raw, "/v1/chat/completions"); string(got) != string(raw) {
			t.Errorf("got %s, want untouched", got)
		}
	})
}

func TestSanitizeChatBody(t *testing.T) {
	t.Run("caps oversized role tool content deterministically", func(t *testing.T) {
		bigTool := strings.Repeat("H", 25000) + strings.Repeat("M", 15000) + strings.Repeat("T", 15000) // 55000 bytes
		bigUser := strings.Repeat("U", 60000)
		raw, _ := json.Marshal(map[string]any{
			"model": "deepseek-v4-flash",
			"messages": []any{
				map[string]any{"role": "user", "content": bigUser},
				map[string]any{"role": "tool", "tool_call_id": "c1", "content": bigTool},
			},
		})
		got := asMap(t, SanitizeChatBody(raw, "/v1/chat/completions", 48000))
		msgs := got["messages"].([]any)
		if msgs[0].(map[string]any)["content"] != bigUser {
			t.Error("non-tool user message must not be capped")
		}
		toolOut := msgs[1].(map[string]any)["content"].(string)
		if !strings.Contains(toolOut, CappedToolOutputSeparator) {
			t.Error("oversized tool output missing separator")
		}
		if !strings.HasPrefix(toolOut, strings.Repeat("H", 20000)) {
			t.Error("tool output head mismatch")
		}
		if !strings.HasSuffix(toolOut, strings.Repeat("T", 12000)) {
			t.Error("tool output tail mismatch")
		}
	})

	t.Run("small tool output returns exact original bytes", func(t *testing.T) {
		raw := []byte(`{"model":"m1","messages":[{"role":"tool","content":"short"}]}`)
		if got := SanitizeChatBody(raw, "/v1/chat/completions", 48000); string(got) != string(raw) {
			t.Errorf("got %s, want exact original bytes", got)
		}
	})

	t.Run("disabled when maxToolBytes <= 0 or non-chat path", func(t *testing.T) {
		raw := []byte(`{"messages":[{"role":"tool","content":"` + strings.Repeat("x", 100) + `"}]}`)
		if got := SanitizeChatBody(raw, "/v1/chat/completions", 0); string(got) != string(raw) {
			t.Error("maxToolBytes=0 must disable capping")
		}
		if got := SanitizeChatBody(raw, "/v1/messages", 10); string(got) != string(raw) {
			t.Error("non-chat path must be untouched")
		}
	})
}
