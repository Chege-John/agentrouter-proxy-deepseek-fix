package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// FrameClassifier is the carry-over SSE frame parser ported from stream.mjs
// l.100-165. SSE blocks are blank-line separated; each block is classified as
// terminal (`event: message_stop` / `data: [DONE]`), data (at least one
// non-comment field line) or noise (comment lines `: …` only, or `event: ping`
// liveness frames). Raw chunks are forwarded verbatim regardless of this
// analysis, the classifier only tracks what has been seen, so short events
// and markers split across TCP chunks still count.
type FrameClassifier struct {
	carry             []byte
	trailingCR        bool
	frameTooLarge     bool
	terminalError     string
	sawDataEvent      bool
	sawOutput         bool
	replayUnsafe      bool
	generatedOutput   bool
	usefulOutput      bool
	sawMessageStop    bool
	responseCompleted bool
	anthropicActivity bool
	chatChoices       map[int]bool
	sawReasoning      bool
	onMessageStop     func()
	logDebug          func(format string, args ...any)
	inputTokens       int
	outputTokens      int
	cacheRead         int
	cacheWrite        int
	reasoningTokens   int
}

// NewFrameClassifier returns a classifier with empty carry. The callbacks may
// be nil: onMessageStop fires each time a terminal marker is classified;
// logDebug receives the token-usage line for data frames carrying usage
// fields.
func NewFrameClassifier(onMessageStop func(), logDebug func(format string, args ...any)) *FrameClassifier {
	return &FrameClassifier{onMessageStop: onMessageStop, logDebug: logDebug}
}

// Analyze ingests raw SSE text (chunk boundaries are irrelevant) and classifies
// every complete block. \r\n and lone \r are normalized to \n first, exactly
// like the Node regex replace.
func (c *FrameClassifier) Analyze(text []byte) {
	if len(text) == 0 || c.frameTooLarge {
		return
	}
	if c.trailingCR && text[0] == '\n' {
		text = text[1:]
	}
	c.trailingCR = len(text) > 0 && text[len(text)-1] == '\r'
	s := strings.ReplaceAll(string(text), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	if len(c.carry) != 0 {
		// The previous chunk contains no complete delimiter. Rescan only
		// its last byte, which may pair with the first byte of this chunk.
		previousLen := len(c.carry)
		searchStart := previousLen - 1
		c.carry = append(c.carry, s...)
		idx := bytes.Index(c.carry[searchStart:], []byte("\n\n"))
		if idx < 0 {
			c.checkPendingSize()
			return
		}
		end := searchStart + idx
		if end > maxSSEFrameBytes {
			c.frameTooLarge = true
			return
		}
		c.classifyBlock(string(c.carry[:end]))
		s = s[end+2-previousLen:]
		c.carry = nil
	}
	for {
		idx := strings.Index(s, "\n\n")
		if idx == -1 {
			c.carry = append(c.carry, s...)
			c.checkPendingSize()
			break
		}
		if idx > maxSSEFrameBytes {
			c.frameTooLarge = true
			break
		}
		c.classifyBlock(s[:idx])
		s = s[idx+2:]
	}
}

// AnalyzeUsage reads accounting data from a withheld event without treating
// its hidden output or terminal marker as delivered assistant content.
func (c *FrameClassifier) AnalyzeUsage(text []byte) {
	accounting := NewFrameClassifier(nil, c.logDebug)
	accounting.Analyze(text)
	accounting.Flush()
	c.inputTokens = max(c.inputTokens, accounting.inputTokens)
	c.outputTokens = max(c.outputTokens, accounting.outputTokens)
	c.cacheRead = max(c.cacheRead, accounting.cacheRead)
	c.cacheWrite = max(c.cacheWrite, accounting.cacheWrite)
	c.reasoningTokens = max(c.reasoningTokens, accounting.reasoningTokens)
	c.sawReasoning = c.sawReasoning || accounting.sawReasoning
}

func (c *FrameClassifier) checkPendingSize() {
	if n := len(c.carry); n > maxSSEFrameBytes {
		c.frameTooLarge = n != maxSSEFrameBytes+1 || c.carry[n-1] != '\n'
	}
}

// Flush classifies the remaining partial block at a clean stream end (the
// Node flushCarry appends a synthetic blank line first).
func (c *FrameClassifier) Flush() {
	if len(c.carry) == 0 || c.frameTooLarge {
		return
	}
	pending := c.carry
	c.carry = nil
	c.classifyBlock(string(pending))
}

// SawDataEvent reports whether at least one real SSE event block arrived
// (comment-only keepalive lines and `event: ping` frames are NOT data).
func (c *FrameClassifier) SawDataEvent() bool {
	return c.sawDataEvent
}

// SawOutput reports whether any output/token-carrying data event arrived
// (ignoring pre-output Responses API lifecycle events like response.created
// and response.in_progress).
func (c *FrameClassifier) SawOutput() bool {
	return c.sawOutput
}

// SawMessageStop reports whether a terminal marker was seen (`event:
// message_stop` or `data: [DONE]`), across chunk boundaries.
func (c *FrameClassifier) SawMessageStop() bool {
	return c.sawMessageStop
}

// SawReasoning reports whether any reasoning tokens or reasoning/thinking
// stream deltas were observed.
func (c *FrameClassifier) SawReasoning() bool {
	return c.sawReasoning
}

// Usage returns the token totals accumulated from every data frame that
// carried usage fields (Anthropic message_start/message_delta or OpenAI
// chunks).
func (c *FrameClassifier) Usage() Usage {
	return Usage{Input: c.inputTokens, Output: c.outputTokens, CacheRead: c.cacheRead, CacheWrite: c.cacheWrite, Reasoning: c.reasoningTokens}
}

func (c *FrameClassifier) classifyBlock(block string) {
	hasField := false
	hasData := false
	var event, data string
	var multiline strings.Builder
	for _, line := range strings.Split(block, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ":") {
			continue
		}
		hasField = true
		field, value, ok := strings.Cut(strings.TrimLeft(line, " \t"), ":")
		if !ok {
			continue
		}
		switch strings.ToLower(field) {
		case "data":
			value = strings.TrimPrefix(value, " ")
			if !hasData {
				data, hasData = value, true
				continue
			}
			if multiline.Len() == 0 {
				multiline.WriteString(data)
			}
			multiline.WriteByte('\n')
			multiline.WriteString(value)
		case "event":
			event = strings.TrimSpace(value)
		}
	}
	if event == "ping" {
		return
	}
	if hasField {
		c.sawDataEvent = true
	}
	switch event {
	case "", "response.created", "response.in_progress":
	default:
		c.sawOutput = true
	}
	if multiline.Len() != 0 {
		data = multiline.String()
	}
	payloadType := c.observeData(strings.TrimSpace(data), event)
	c.responseCompleted = c.responseCompleted || event == "response.completed" || payloadType == "response.completed"
	c.anthropicActivity = c.anthropicActivity || isAnthropicActivity(event) || isAnthropicActivity(payloadType)
	switch {
	case isTerminalError(event):
		c.terminalError = event
	case isTerminalError(payloadType):
		c.terminalError = payloadType
	case event == "message_stop", event == "response.completed",
		payloadType == "message_stop", payloadType == "response.completed", payloadType == "[DONE]":
		c.sawMessageStop = true
		if c.onMessageStop != nil {
			c.onMessageStop()
		}
	}
}

func isAnthropicActivity(event string) bool {
	switch event {
	case "message_start", "message_delta", "content_block_start", "content_block_delta", "content_block_stop":
		return true
	}
	return false
}

func (c *FrameClassifier) chatCompleted() bool {
	for _, finished := range c.chatChoices {
		if !finished {
			return false
		}
	}
	return len(c.chatChoices) > 0
}

func isTerminalError(event string) bool {
	switch event {
	case "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error":
		return true
	}
	return false
}

func (c *FrameClassifier) observeData(data, event string) string {
	switch data {
	case "":
		return ""
	case "[DONE]":
		return "[DONE]"
	}
	var payload map[string]any
	if json.Unmarshal([]byte(data), &payload) != nil {
		// An unknown payload may contain output. Avoid replaying the request.
		c.sawOutput = true
		return ""
	}
	kind, _ := payload["type"].(string)
	if kind == "" {
		kind = event
	}
	if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
		if c.chatChoices == nil {
			c.chatChoices = make(map[int]bool)
		}
		for index, raw := range choices {
			choice, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if value, ok := choice["index"].(float64); ok {
				index = int(value)
			}
			reason, _ := choice["finish_reason"].(string)
			c.chatChoices[index] = c.chatChoices[index] || reason != ""
			delta, _ := choice["delta"].(map[string]any)
			c.generatedOutput = c.generatedOutput || hasGeneratedChatOutput(choice, delta)
			c.usefulOutput = c.usefulOutput || usefulChatOutput(choice, delta)
		}
	}
	if !c.usefulOutput {
		switch kind {
		case "response.output_text.delta", "response.refusal.delta", "response.output_audio.delta", "response.output_audio_transcript.delta", "response.function_call_arguments.delta", "response.mcp_call_arguments.delta":
			c.usefulOutput = hasTextField(payload, "delta")
		case "response.output_text.done", "response.output_audio_transcript.done":
			c.usefulOutput = hasTextField(payload, "text")
		case "response.output_audio.done":
			c.usefulOutput = hasTextField(payload, "audio", "data", "transcript")
		case "response.refusal.done":
			c.usefulOutput = hasTextField(payload, "refusal")
		case "response.content_part.added", "response.content_part.done":
			part, _ := payload["part"].(map[string]any)
			c.usefulOutput = usefulResponsesPart(part)
		case "response.completed":
			c.usefulOutput = usefulResponsesResponse(payload["response"])
		case "response.function_call_arguments.done", "response.mcp_call_arguments.done":
			c.usefulOutput = hasTextField(payload, "arguments")
		case "response.output_item.added", "response.output_item.done":
			item, _ := payload["item"].(map[string]any)
			c.usefulOutput = usefulResponsesItem(item)
		case "content_block_start", "content_block_delta":
			block, _ := payload["content_block"].(map[string]any)
			delta, _ := payload["delta"].(map[string]any)
			c.usefulOutput = hasTextField(block, "text", "name", "data") || hasTextField(delta, "text", "partial_json")
		}
	}
	if !c.generatedOutput && strings.HasPrefix(kind, "response.") {
		c.generatedOutput = hasGeneratedResponsesOutput(kind, payload)
	}
	if !c.generatedOutput && isAnthropicActivity(kind) {
		block, _ := payload["content_block"].(map[string]any)
		delta, _ := payload["delta"].(map[string]any)
		blockType, _ := block["type"].(string)
		c.generatedOutput = blockType == "tool_use" || blockType == "server_tool_use" ||
			hasTextField(block, "text", "thinking", "data") ||
			hasTextField(delta, "text", "thinking", "partial_json")
	}
	if kind != "response.created" && kind != "response.in_progress" {
		c.sawOutput = true
	}
	if c.logDebug != nil {
		c.tokenUsage(payload)
	}
	u := usageFromPayload(payload)
	c.inputTokens = max(c.inputTokens, u.Input)
	c.outputTokens = max(c.outputTokens, u.Output)
	c.cacheRead = max(c.cacheRead, u.CacheRead)
	c.cacheWrite = max(c.cacheWrite, u.CacheWrite)
	c.reasoningTokens = max(c.reasoningTokens, u.Reasoning)
	c.sawReasoning = c.sawReasoning || u.Reasoning > 0 || hasReasoningDelta(payload)
	c.generatedOutput = c.generatedOutput || u.Output > 0 || u.Reasoning > 0
	// Lifecycle events may carry usage even when an output event never arrived.
	c.sawOutput = c.sawOutput || c.generatedOutput
	// A lifecycle frame may already represent billable work, even with
	// no generated tokens. Keep replay safety separate from output metrics.
	if kind == "response.created" || kind == "response.in_progress" {
		response, _ := payload["response"].(map[string]any)
		output, _ := response["output"].([]any)
		c.replayUnsafe = c.replayUnsafe || payload["usage"] != nil || response["usage"] != nil ||
			len(output) > 0 || c.sawReasoning || response["error"] != nil
	}
	if payload["error"] != nil && !isTerminalError(kind) {
		return "error"
	}
	return kind
}

func hasTextField(payload map[string]any, fields ...string) bool {
	for _, field := range fields {
		if value, _ := payload[field].(string); value != "" {
			return true
		}
	}
	return false
}

func hasGeneratedChatOutput(choice, delta map[string]any) bool {
	for _, field := range []string{"content", "reasoning_content", "reasoning", "refusal"} {
		if value, _ := delta[field].(string); value != "" {
			return true
		}
	}
	tools, _ := delta["tool_calls"].([]any)
	function, _ := delta["function_call"].(map[string]any)
	audio, _ := delta["audio"].(map[string]any)
	text, _ := choice["text"].(string)
	return len(tools) > 0 || len(function) > 0 || len(audio) > 0 || text != ""
}

func hasGeneratedResponsesOutput(kind string, payload map[string]any) bool {
	if strings.HasSuffix(kind, ".delta") {
		delta, _ := payload["delta"].(string)
		return delta != ""
	}
	switch kind {
	case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		text, _ := payload["text"].(string)
		return text != ""
	case "response.refusal.done":
		refusal, _ := payload["refusal"].(string)
		return refusal != ""
	case "response.content_part.added", "response.content_part.done":
		part, _ := payload["part"].(map[string]any)
		return usefulResponsesPart(part)
	case "response.completed":
		return usefulResponsesResponse(payload["response"])
	case "response.function_call_arguments.done", "response.mcp_call_arguments.done":
		arguments, _ := payload["arguments"].(string)
		return arguments != ""
	case "response.output_item.added", "response.output_item.done":
		item, _ := payload["item"].(map[string]any)
		itemType, _ := item["type"].(string)
		if strings.HasSuffix(itemType, "_call") {
			return true
		}
		for _, field := range []string{"content", "summary"} {
			parts, _ := item[field].([]any)
			for _, raw := range parts {
				part, _ := raw.(map[string]any)
				text, _ := part["text"].(string)
				refusal, _ := part["refusal"].(string)
				if text != "" || refusal != "" {
					return true
				}
			}
		}
	}
	return false
}

func usefulResponsesResponse(raw any) bool {
	response, _ := raw.(map[string]any)
	output, _ := response["output"].([]any)
	for _, rawItem := range output {
		item, _ := rawItem.(map[string]any)
		if usefulResponsesItem(item) {
			return true
		}
	}
	return false
}

// tokenUsage mirrors the debug log of stream.mjs: parse the data: payload and,
// when usage tokens are present, emit
// `TOKEN USAGE: input_tokens=X, output_tokens=Y` (X/Y are "N/A" when only the
// other side was found). Null values are treated as absent, like the Node
// nullish-coalescing chain.
func (c *FrameClassifier) tokenUsage(parsed map[string]any) {
	input, inputOK := tokenAt(parsed, []string{"message", "usage", "input_tokens"})
	if !inputOK {
		input, inputOK = tokenAt(parsed, []string{"response", "usage", "input_tokens"})
	}
	if !inputOK {
		input, inputOK = tokenAt(parsed, []string{"usage", "prompt_tokens"})
	}
	if !inputOK {
		input, inputOK = tokenAt(parsed, []string{"usage", "input_tokens"})
	}
	output, outputOK := tokenAt(parsed, []string{"message", "usage", "output_tokens"})
	if !outputOK {
		output, outputOK = tokenAt(parsed, []string{"response", "usage", "output_tokens"})
	}
	if !outputOK {
		output, outputOK = tokenAt(parsed, []string{"usage", "completion_tokens"})
	}
	if !outputOK {
		output, outputOK = tokenAt(parsed, []string{"usage", "output_tokens"})
	}
	if !inputOK && !outputOK {
		return
	}
	inputS, outputS := "N/A", "N/A"
	if inputOK {
		inputS = fmt.Sprint(input)
	}
	if outputOK {
		outputS = fmt.Sprint(output)
	}
	if c.logDebug != nil {
		c.logDebug("TOKEN USAGE: input_tokens=%s, output_tokens=%s", inputS, outputS)
	}
}

// hasReasoningDelta reports whether an SSE data JSON payload carries
// thinking or reasoning content deltas (OpenAI reasoning_content/reasoning,
// Anthropic thinking_delta/thinking block, or Responses reasoning events).
func hasReasoningDelta(parsed map[string]any) bool {
	if t, _ := parsed["type"].(string); t == "thinking_delta" || strings.HasPrefix(t, "response.reasoning") {
		return true
	}
	if delta, ok := parsed["delta"].(map[string]any); ok {
		if dt, _ := delta["type"].(string); dt == "thinking_delta" {
			return true
		}
	}
	if cb, ok := parsed["content_block"].(map[string]any); ok {
		if cbt, _ := cb["type"].(string); cbt == "thinking" {
			return true
		}
	}
	if choices, ok := parsed["choices"].([]any); ok {
		for _, ch := range choices {
			cm, ok := ch.(map[string]any)
			if !ok {
				continue
			}
			delta, ok := cm["delta"].(map[string]any)
			if !ok {
				continue
			}
			if rc, ok := delta["reasoning_content"].(string); ok && rc != "" {
				return true
			}
			if r, ok := delta["reasoning"].(string); ok && r != "" {
				return true
			}
		}
	}
	return false
}

// tokenAt walks a JSON path, treating any missing key or null value (JS
// nullish) as absent.
func tokenAt(m map[string]any, path []string) (any, bool) {
	cur := any(m)
	for _, key := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := mm[key]
		if !ok || v == nil {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func usefulChatOutput(choice, delta map[string]any) bool {
	if hasTextField(delta, "content", "refusal") || hasTextField(choice, "text") {
		return true
	}
	audio, _ := delta["audio"].(map[string]any)
	function, _ := delta["function_call"].(map[string]any)
	if hasTextField(audio, "data", "transcript") || hasTextField(function, "name", "arguments") {
		return true
	}
	tools, _ := delta["tool_calls"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if hasTextField(fn, "name", "arguments") {
			return true
		}
	}
	return false
}

func usefulResponsesItem(item map[string]any) bool {
	itemType, _ := item["type"].(string)
	if strings.HasSuffix(itemType, "_call") && hasTextField(item, "name", "arguments") {
		return true
	}
	role, _ := item["role"].(string)
	if itemType != "message" || (role != "" && role != "assistant") {
		return false
	}
	content, _ := item["content"].([]any)
	for _, raw := range content {
		part, _ := raw.(map[string]any)
		if usefulResponsesPart(part) {
			return true
		}
	}
	return false
}

func usefulResponsesPart(part map[string]any) bool {
	partType, _ := part["type"].(string)
	switch partType {
	case "output_text":
		return hasTextField(part, "text")
	case "refusal":
		return hasTextField(part, "refusal", "text")
	case "output_audio":
		return hasTextField(part, "audio", "data", "transcript")
	default:
		return false
	}
}
