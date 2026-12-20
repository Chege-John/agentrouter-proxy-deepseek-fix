package proxy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"
)

type textStreamKey struct {
	responses bool
	index     int
	part      int
	item      string
}

type textFilters struct {
	streams          map[textStreamKey]*ThinkStripper
	snapshotOpen     bool
	rejectedTerminal []byte
}

func (f *textFilters) filter(key textStreamKey, content string) string {
	stripper := f.streams[key]
	if stripper == nil {
		if !strings.Contains(content, "<") {
			return content
		}
		stripper = NewThinkStripper()
	}
	visible := string(stripper.Process([]byte(content)))
	if stripper.Unterminated() || stripper.pendingLen > 0 {
		if f.streams == nil {
			f.streams = make(map[textStreamKey]*ThinkStripper)
		}
		f.streams[key] = stripper
	} else {
		delete(f.streams, key)
	}
	return visible
}
func (f *textFilters) Unterminated() bool {
	if f.snapshotOpen {
		return true
	}
	for _, s := range f.streams {
		if s.Unterminated() {
			return true
		}
	}
	return false
}
func (f *textFilters) flush(separator []byte) []byte {
	return f.flushText(separator, nil)
}

func (f *textFilters) flushText(separator []byte, matches func(textStreamKey) bool) []byte {
	var result []byte
	keys := make([]textStreamKey, 0, len(f.streams))
	for key := range f.streams {
		if matches == nil || matches(key) {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b textStreamKey) int {
		if n := cmp.Compare(a.index, b.index); n != 0 {
			return n
		}
		if n := cmp.Compare(a.part, b.part); n != 0 {
			return n
		}
		return cmp.Compare(a.item, b.item)
	})
	for _, key := range keys {
		s := f.streams[key]
		tail, open := s.Flush()
		if !open {
			delete(f.streams, key)
		}
		if open || len(tail) == 0 {
			continue
		}
		var event any
		if !key.responses {
			event = map[string]any{"choices": []any{map[string]any{"index": key.index, "delta": map[string]string{"content": string(tail)}}}}
		} else {
			event = map[string]any{"type": "response.output_text.delta", "output_index": key.index, "content_index": key.part, "item_id": key.item, "delta": string(tail)}
		}
		data, _ := json.Marshal(event)
		result = append(result, []byte("data: ")...)
		result = append(result, data...)
		result = append(result, separator...)
	}
	return result
}

func responseTextKey(message map[string]json.RawMessage) textStreamKey {
	key := textStreamKey{responses: true}
	_ = json.Unmarshal(message["output_index"], &key.index)
	_ = json.Unmarshal(message["content_index"], &key.part)
	_ = json.Unmarshal(message["item_id"], &key.item)
	return key
}

// Snapshots repeat the full text of a part, so filter them independently
// from its deltas. Walk only assistant output text fields.
func (f *textFilters) stripResponseSnapshot(raw json.RawMessage, path ...string) json.RawMessage {
	if len(path) == 0 {
		var value string
		if json.Unmarshal(raw, &value) != nil || !strings.Contains(value, thinkOpenTag) {
			return raw
		}
		stripper := NewThinkStripper()
		text := stripper.Process([]byte(value))
		tail, open := stripper.Flush()
		f.snapshotOpen = f.snapshotOpen || open
		filtered, _ := json.Marshal(string(append(text, tail...)))
		return filtered
	}
	if path[0] == "*" {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return raw
		}
		changed := false
		for i, item := range items {
			items[i] = f.stripResponseSnapshot(item, path[1:]...)
			changed = changed || !bytes.Equal(items[i], item)
		}
		if changed {
			encoded, _ := json.Marshal(items)
			return encoded
		}
		return raw
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return raw
	}
	var kind, role string
	_ = json.Unmarshal(object["type"], &kind)
	_ = json.Unmarshal(object["role"], &role)
	field := path[0]
	if (field == "content" && (kind != "message" || (role != "" && role != "assistant"))) ||
		(field == "text" && kind != "output_text") {
		return raw
	}
	before := object[field]
	after := f.stripResponseSnapshot(before, path[1:]...)
	if bytes.Equal(before, after) {
		return raw
	}
	object[field] = after
	encoded, _ := json.Marshal(object)
	return encoded
}

func nextSSESeparator(input []byte) (int, []byte) {
	lineStart, previousBreak := 0, 0
	for lineStart < len(input) {
		lineEnd := bytes.IndexAny(input[lineStart:], "\r\n")
		if lineEnd < 0 {
			break
		}
		lineEnd += lineStart
		next := lineEnd + 1
		if input[lineEnd] == '\r' && next < len(input) && input[next] == '\n' {
			next++
		}
		if lineEnd == lineStart {
			return previousBreak, input[previousBreak:next]
		}
		previousBreak, lineStart = lineEnd, next
	}
	return -1, nil
}

func stripChatTextFrames(input []byte, filters *textFilters) []byte {
	// With no pending tag, only literal or JSON-escaped '<' can start one.
	if !filters.snapshotOpen && len(filters.streams) == 0 && !bytes.ContainsAny(input, "<\\") {
		return input
	}
	output := make([]byte, 0, len(input))
	for len(input) > 0 {
		end, sep := nextSSESeparator(input)
		if end < 0 {
			return append(output, input...)
		}
		frame := input[:end]
		normalized := strings.ReplaceAll(strings.ReplaceAll(string(frame), "\r\n", "\n"), "\r", "\n")
		lines := strings.Split(normalized, "\n")
		var data []string
		var event string
		for _, line := range lines {
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			} else if value, ok := strings.CutPrefix(line, "event:"); ok {
				event = strings.TrimSpace(value)
			}
		}
		payload := strings.Join(data, "\n")
		kind := event
		var message map[string]json.RawMessage
		if json.Unmarshal([]byte(payload), &message) == nil && message != nil {
			changed := false
			_ = json.Unmarshal(message["type"], &kind)
			if kind == "" {
				kind = event
			}
			setSnapshot := func(field string, path ...string) {
				before := message[field]
				after := filters.stripResponseSnapshot(before, path...)
				if !bytes.Equal(before, after) {
					message[field] = after
					changed = true
				}
			}
			if kind == "response.output_text.delta" {
				var content string
				if json.Unmarshal(message["delta"], &content) == nil {
					filtered := filters.filter(responseTextKey(message), content)
					if filtered != content {
						message["delta"], _ = json.Marshal(filtered)
						changed = true
					}
				}
			}
			switch kind {
			case "response.output_text.done", "response.content_part.done", "response.output_item.done":
				key := responseTextKey(message)
				output = append(output, filters.flushText(sep, func(stream textStreamKey) bool {
					return stream.responses && stream.index == key.index &&
						(kind == "response.output_item.done" || stream.part == key.part) &&
						(key.item == "" || stream.item == key.item)
				})...)
			}
			// Added events may already contain text. Only done events above
			// should flush partial tags from the running delta stream.
			switch kind {
			case "response.output_text.done":
				setSnapshot("text")
			case "response.content_part.added", "response.content_part.done":
				setSnapshot("part", "text")
			case "response.output_item.added", "response.output_item.done":
				setSnapshot("item", "content", "*", "text")
			case "response.completed", "response.incomplete", "response.failed", "response.cancelled", "response.canceled":
				setSnapshot("response", "output", "*", "content", "*", "text")
			}
			var choices []json.RawMessage
			if json.Unmarshal(message["choices"], &choices) == nil {
				for i, raw := range choices {
					var choice map[string]json.RawMessage
					var delta map[string]json.RawMessage
					if json.Unmarshal(raw, &choice) != nil || json.Unmarshal(choice["delta"], &delta) != nil {
						continue
					}
					var content string
					if json.Unmarshal(delta["content"], &content) != nil {
						continue
					}
					index := i
					_ = json.Unmarshal(choice["index"], &index)
					filtered := filters.filter(textStreamKey{index: index}, content)
					if filtered != content {
						delta["content"], _ = json.Marshal(filtered)
						choice["delta"], _ = json.Marshal(delta)
						choices[i], _ = json.Marshal(choice)
						changed = true
					}
				}
				if changed && kind != "response.output_text.delta" {
					message["choices"], _ = json.Marshal(choices)
				}
			}
			if changed {
				encoded, _ := json.Marshal(message)
				replacement := make([]string, 0, len(lines))
				inserted := false
				for _, line := range lines {
					if strings.HasPrefix(line, "data:") {
						if !inserted {
							replacement = append(replacement, "data: "+string(encoded))
							inserted = true
						}
					} else {
						replacement = append(replacement, line)
					}
				}
				frame = []byte(strings.Join(replacement, "\n"))
			}
		}
		failed := isTerminalError(kind) || isTerminalError(event)
		completed := kind == "response.completed" || event == "response.completed" || strings.TrimSpace(payload) == "[DONE]"
		if failed || completed {
			output = append(output, filters.flush(sep)...)
			if !failed && filters.Unterminated() {
				// Keep the upstream usage for accounting, but never send a
				// success marker after an incomplete thinking span.
				filters.rejectedTerminal = input[:end+len(sep)]
				return output
			}
		}
		output = append(output, frame...)
		output = append(output, sep...)
		input = input[end+len(sep):]
	}
	return output
}
