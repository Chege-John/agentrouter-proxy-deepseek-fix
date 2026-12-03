package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// RequestSummary mirrors the shape returned by summarizeRequest().
type RequestSummary struct {
	Method       string
	Path         string
	BodyBytes    int
	ParseOK      bool
	Model        string
	Stream       bool
	MaxTokens    *int
	MessageCount *int
}

// SummarizeRequest parses the raw JSON body once and extracts the routing /
// telemetry fields used by the handler (utils.mjs summarizeRequest). MaxTokens
// and MessageCount are nil when the field is absent or of the wrong type; a
// non-string model yields "". ParseOK is false for any unparseable body.
func SummarizeRequest(raw []byte, path, method string) RequestSummary {
	s := RequestSummary{Method: method, Path: path, BodyBytes: len(raw)}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return s
	}
	s.ParseOK = true
	if m, ok := body["model"].(string); ok {
		s.Model = m
	}
	if b, ok := body["stream"].(bool); ok {
		s.Stream = b // body.stream === true only; other types are false
	}
	if mt, ok := body["max_tokens"].(float64); ok {
		v := int(mt)
		s.MaxTokens = &v
	} else if mot, ok := body["max_output_tokens"].(float64); ok {
		v := int(mot)
		s.MaxTokens = &v
	}
	if msgs, ok := body["messages"].([]any); ok {
		n := len(msgs)
		s.MessageCount = &n
	} else if input, ok := body["input"].([]any); ok {
		n := len(input)
		s.MessageCount = &n
	}
	return s
}

// ResponseHasEmptyOutput reports whether a 200 response carries no usable
// model output (utils.mjs responseHasEmptyOutput): an Anthropic content array
// with no text-carrying part, or an OpenAI choices[0].message.content == "".
// Non-200 statuses, empty bodies and unparseable JSON are never "empty".
func ResponseHasEmptyOutput(statusCode int, body []byte) bool {
	if statusCode != 200 || len(body) == 0 {
		return false
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false
	}
	if parts, ok := parsed["content"].([]any); ok {
		// content.every(part => part?.type !== "text" || !part.text): empty
		// arrays are vacuously "empty"; a part only fails when it is a text
		// part carrying a truthy (JS) text value.
		for _, part := range parts {
			pm, ok := part.(map[string]any)
			if !ok {
				continue // primitives / null: part?.type is undefined ≠ "text"
			}
			if t, _ := pm["type"].(string); t != "text" {
				continue
			}
			if jsFalsy(pm["text"]) {
				continue
			}
			return false
		}
		return true
	}
	choices, ok := parsed["choices"].([]any)
	if !ok || len(choices) == 0 {
		return false
	}
	first, ok := choices[0].(map[string]any)
	if !ok {
		return false
	}
	msg, ok := first["message"].(map[string]any)
	if !ok {
		return false
	}
	content, ok := msg["content"].(string)
	return ok && content == ""
}

// jsFalsy mirrors JavaScript truthiness for JSON values (the `!part.text`
// check): nil, false, "", 0 are falsy; everything else is truthy. (NaN cannot
// appear in JSON.)
func jsFalsy(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case bool:
		return !t
	case string:
		return t == ""
	case float64:
		return t == 0
	default:
		return false
	}
}

// InjectPrompt prepends prompt into the request body (utils.mjs injectPrompt):
// `/v1/messages` bodies get the system prompt merged (a string system is
// prefixed with `prompt\n\n`, an array system has a text part unshifted, an
// absent system is created), `/v1/chat/completions` bodies get a system
// message unshifted. On parse failure, an empty prompt or an empty body the
// original bytes are returned unchanged.
//
// Known deviation: the re-marshalled body is compact JSON with keys sorted
// alphabetically (encoding/json), whereas Node's JSON.stringify preserves the
// original key order. The JSON is semantically identical.
func InjectPrompt(raw []byte, path, prompt string) []byte {
	if prompt == "" || len(raw) == 0 {
		return raw
	}
	if !strings.HasPrefix(path, "/v1/messages") && !strings.HasPrefix(path, "/v1/chat/completions") {
		return raw
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return raw
	}
	if strings.HasPrefix(path, "/v1/messages") {
		switch system := body["system"].(type) {
		case string:
			body["system"] = prompt + "\n\n" + system
		case []any:
			body["system"] = append([]any{
				map[string]any{"type": "text", "text": prompt},
			}, system...)
		default:
			body["system"] = []any{
				map[string]any{"type": "text", "text": prompt},
			}
		}
	}
	if strings.HasPrefix(path, "/v1/chat/completions") {
		if msgs, ok := body["messages"].([]any); ok {
			merged := false
			if len(msgs) > 0 {
				if first, ok := msgs[0].(map[string]any); ok {
					if role, _ := first["role"].(string); role == "system" {
						switch c := first["content"].(type) {
						case string:
							if c == "" {
								first["content"] = prompt
							} else {
								first["content"] = prompt + "\n\n" + c
							}
						case []any:
							first["content"] = append([]any{
								map[string]any{"type": "text", "text": prompt},
							}, c...)
						default:
							first["content"] = prompt
						}
						merged = true
					}
				}
			}
			if !merged {
				body["messages"] = append([]any{
					map[string]any{"role": "system", "content": prompt},
				}, msgs...)
			}
		}
	}
	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}

// EnsureStreamUsage sets "stream_options":{"include_usage":true} on streaming
// /v1/chat/completions requests when stream_options is absent or null, so
// upstream gateways emit token and cache usage in the final SSE chunk.
// Clients that explicitly supply stream_options are left untouched.
func EnsureStreamUsage(raw []byte, path string) []byte {
	if !strings.HasPrefix(path, "/v1/chat/completions") || len(raw) == 0 {
		return raw
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return raw
	}
	stream, ok := body["stream"].(bool)
	if !ok || !stream {
		return raw
	}
	if existing, has := body["stream_options"]; has && existing != nil {
		return raw
	}
	body["stream_options"] = map[string]any{"include_usage": true}
	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}

// CappedToolOutputSeparator separates the head and tail of oversized tool outputs.
const CappedToolOutputSeparator = "\n...[proxy capped oversized tool output]...\n"

const (
	maxToolOutputBytes  = 48000
	toolOutputHeadBytes = 20000
	toolOutputTailBytes = 12000
)

// safeSlicePrefix returns the first maxBytes of s, backing up if slicing on a UTF-8 continuation byte.
func safeSlicePrefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && (s[maxBytes]&0xC0 == 0x80) {
		maxBytes--
	}
	return s[:maxBytes]
}

// safeSliceSuffix returns the last maxBytes of s, moving forward if slicing on a UTF-8 continuation byte.
func safeSliceSuffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && (s[start]&0xC0 == 0x80) {
		start++
	}
	return s[start:]
}

// extractToolNames extracts tool names from a top-level "tools" slice,
// supporting both Responses API ({"name": "..."}) and Chat Completions
// ({"function": {"name": "..."}}) shapes.
func extractToolNames(tools any) []string {
	arr, ok := tools.([]any)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name, ok := m["name"].(string); ok && name != "" {
			names = append(names, name)
			continue
		}
		if fn, ok := m["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok && name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// SanitizeResponsesBody strips stateful Azure OpenAI identifiers and applies
// prefix-cache-preserving optimizations to `/v1/responses` request bodies before forwarding:
//  1. Sets `"store": false` at the top level.
//  2. Deletes `"include"` and `"previous_response_id"` from the top level.
//  3. Sets deterministic `"prompt_cache_key"` at top level if not present or empty
//     (SHA-256 of instructions + tool names in `"tools"`, preserving the key across
//     mid-session user-message compaction).
//  4. Deletes `"reasoning"` from the top level when thinkingMode is `"off"`, or
//     when `"reasoning"` contains `"summary"` or `"effort": "none"`.
//  5. In `"input"` (when a slice of objects):
//     - removes items with `"type" == "reasoning"`
//     - deletes `"id"` and `"encrypted_content"` from remaining items (preserving `"call_id"`)
//     - deletes `"status"` on `"message"` items, and strips `"id"` from nested `"content"` blocks
//     - deterministically caps any `"function_call_output"` item whose `"output"` exceeds
//     48000 bytes (keeping first 20000 and last 12000 bytes) regardless of index,
//     preserving left-to-right prefix cache immutability.
//
// On non-`/v1/responses` paths, empty body, or JSON parse failure, raw is returned unchanged.
// isResponsesPath reports whether path targets /v1/responses or a sub-route (ignoring query string).
func isResponsesPath(path string) bool {
	base := strings.SplitN(path, "?", 2)[0]
	return base == "/v1/responses" || strings.HasPrefix(base, "/v1/responses/")
}

func SanitizeResponsesBody(raw []byte, path string, thinkingMode ...string) []byte {
	if !isResponsesPath(path) || len(raw) == 0 {
		return raw
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return raw
	}
	body["store"] = false
	delete(body, "include")
	delete(body, "previous_response_id")

	mode := ""
	if len(thinkingMode) > 0 {
		mode = strings.ToLower(strings.TrimSpace(thinkingMode[0]))
	}
	if mode == "off" {
		delete(body, "reasoning")
	} else if rMap, ok := body["reasoning"].(map[string]any); ok {
		_, hasSummary := rMap["summary"]
		effort, _ := rMap["effort"].(string)
		if hasSummary || effort == "none" {
			delete(body, "reasoning")
		}
	}

	if input, ok := body["input"].([]any); ok {
		filtered := make([]any, 0, len(input))
		for _, item := range input {
			obj, isObj := item.(map[string]any)
			if !isObj {
				filtered = append(filtered, item)
				continue
			}
			itemType, _ := obj["type"].(string)
			if itemType == "reasoning" {
				continue
			}
			delete(obj, "id")
			delete(obj, "encrypted_content")
			if itemType == "message" {
				delete(obj, "status")
			}
			if contentArr, isArr := obj["content"].([]any); isArr {
				for _, cItem := range contentArr {
					if cMap, isMap := cItem.(map[string]any); isMap {
						delete(cMap, "id")
					}
				}
			}
			// Position-independent ceiling on oversized tool outputs so historical
			// prefix items never mutate as new turns are appended.
			if itemType == "function_call_output" {
				if outStr, ok := obj["output"].(string); ok && len(outStr) > maxToolOutputBytes {
					obj["output"] = safeSlicePrefix(outStr, toolOutputHeadBytes) + CappedToolOutputSeparator + safeSliceSuffix(outStr, toolOutputTailBytes)
				}
			}
			filtered = append(filtered, obj)
		}

		body["input"] = filtered
	}

	// Deterministic prompt_cache_key: if not already present (or empty), compute SHA-256
	// from instructions + tool names so mid-session user-message compaction preserves routing.
	pck, _ := body["prompt_cache_key"].(string)
	if strings.TrimSpace(pck) == "" {
		instructions, _ := body["instructions"].(string)
		toolNames := extractToolNames(body["tools"])
		baseKey := instructions + "\n" + strings.Join(toolNames, ",")
		h := sha256.Sum256([]byte(baseKey))
		body["prompt_cache_key"] = "oc_" + hex.EncodeToString(h[:])[:16]
	}

	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}

// SanitizeChatBody deterministically caps oversized role:"tool" message
// contents on /v1/chat/completions (keeping head + tail) so historical turns
// stay bounded and prefix-cache immutable. Returns raw untouched if no tool
// message exceeds maxToolBytes, maxToolBytes <= 0, or on non-chat paths.
func SanitizeChatBody(raw []byte, path string, maxToolBytes int) []byte {
	if !strings.HasPrefix(path, "/v1/chat/completions") || maxToolBytes <= 0 || len(raw) == 0 {
		return raw
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return raw
	}
	msgs, ok := body["messages"].([]any)
	if !ok {
		return raw
	}
	headBytes, tailBytes := toolOutputHeadBytes, toolOutputTailBytes
	if maxToolBytes != maxToolOutputBytes {
		headBytes = maxToolBytes / 2
		tailBytes = maxToolBytes / 4
	}
	changed := false
	for _, item := range msgs {
		mm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := mm["role"].(string)
		if role != "tool" {
			continue
		}
		content, ok := mm["content"].(string)
		if !ok || len(content) <= maxToolBytes {
			continue
		}
		if headBytes+tailBytes+len(CappedToolOutputSeparator) >= maxToolBytes {
			mm["content"] = safeSlicePrefix(content, maxToolBytes)
		} else {
			mm["content"] = safeSlicePrefix(content, headBytes) + CappedToolOutputSeparator + safeSliceSuffix(content, tailBytes)
		}
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}
