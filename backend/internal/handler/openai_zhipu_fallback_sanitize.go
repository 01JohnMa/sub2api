package handler

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// zhipuFallbackSanitization describes how a request must be rewritten before it
// can be replayed against the DeepSeek fallback target. Items that only the
// source provider can interpret (opaque reasoning, server-held references) are
// dropped instead of rejecting the whole request; the conversation itself and
// its tool pairs are preserved.
type zhipuFallbackSanitization struct {
	Body                  []byte
	DroppedReasoning      int
	DroppedItemReferences int
	DroppedToolItems      int
	DroppedServerHistory  bool
}

func (s *zhipuFallbackSanitization) droppedItems() int {
	if s == nil {
		return 0
	}
	return s.DroppedReasoning + s.DroppedItemReferences + s.DroppedToolItems
}

// zhipuSelfContainedMinMessages is the number of message items a request must
// already carry before its server-side continuation handle may be dropped. A
// delta request (new user turn plus tool outputs) stays far below this, so it
// keeps today's "not portable" behaviour instead of being replayed without the
// conversation it refers to.
const zhipuSelfContainedMinMessages = 10

var zhipuServerHeldHistoryFields = []string{"previous_response_id", "conversation", "container"}

func zhipuToolCallItemType(typ string) bool {
	switch strings.TrimSpace(typ) {
	case "tool_call", "function_call", "local_shell_call", "tool_search_call", "custom_tool_call", "mcp_tool_call":
		return true
	default:
		return false
	}
}

func zhipuToolOutputItemType(typ string) bool {
	switch strings.TrimSpace(typ) {
	case "function_call_output", "tool_search_output", "custom_tool_call_output", "mcp_tool_call_output":
		return true
	default:
		return false
	}
}

func zhipuHasServerHeldHistory(body []byte) bool {
	for _, field := range zhipuServerHeldHistoryFields {
		if v := gjson.GetBytes(body, field); v.Exists() && v.Type != gjson.Null && v.String() != "" {
			return true
		}
	}
	return false
}

// zhipuInputLooksSelfContained reports whether the input array already carries a
// long conversation, so dropping previous_response_id loses nothing.
func zhipuInputLooksSelfContained(items []gjson.Result) bool {
	messages, userMessages := 0, 0
	for _, item := range items {
		if item.Get("type").String() != "message" {
			continue
		}
		messages++
		if item.Get("role").String() == "user" {
			userMessages++
		}
	}
	return messages >= zhipuSelfContainedMinMessages && userMessages > 0
}

func zhipuStripEncryptedInclude(body []byte) []byte {
	include := gjson.GetBytes(body, "include")
	if !include.IsArray() {
		return body
	}
	entries := include.Array()
	kept := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.String() == "reasoning.encrypted_content" {
			continue
		}
		kept = append(kept, entry.String())
	}
	if len(kept) == len(entries) {
		return body
	}
	if len(kept) == 0 {
		stripped, err := sjson.DeleteBytes(body, "include")
		if err != nil {
			return body
		}
		return stripped
	}
	raw, err := json.Marshal(kept)
	if err != nil {
		return body
	}
	stripped, err := sjson.SetRawBytes(body, "include", raw)
	if err != nil {
		return body
	}
	return stripped
}

// planZhipuFallbackSanitization decides whether the request can be replayed
// against another provider at all and, when possible, returns the rewritten
// body. The second result is false for requests whose history lives on the
// source side and is not restated in-band.
func planZhipuFallbackSanitization(body []byte) (*zhipuFallbackSanitization, bool) {
	if len(body) == 0 {
		return nil, true
	}
	serverHeld := zhipuHasServerHeldHistory(body)
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		if serverHeld {
			return nil, false
		}
		return nil, true
	}
	items := input.Array()
	if serverHeld && !zhipuInputLooksSelfContained(items) {
		return nil, false
	}

	calls := make(map[string]struct{}, len(items))
	outputs := make(map[string]struct{}, len(items))
	for _, item := range items {
		callID := strings.TrimSpace(item.Get("call_id").String())
		if callID == "" {
			continue
		}
		switch {
		case zhipuToolCallItemType(item.Get("type").String()):
			calls[callID] = struct{}{}
		case zhipuToolOutputItemType(item.Get("type").String()):
			outputs[callID] = struct{}{}
		}
	}

	stats := &zhipuFallbackSanitization{}
	kept := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		typ := item.Get("type").String()
		switch {
		case typ == "reasoning":
			// Reasoning items without ciphertext are portable; only opaque
			// provider-owned reasoning has to go.
			if value := item.Get("encrypted_content"); value.Exists() && value.Type != gjson.Null && value.String() != "" {
				stats.DroppedReasoning++
				changed = true
				continue
			}
		case typ == "item_reference":
			stats.DroppedItemReferences++
			changed = true
			continue
		case zhipuToolCallItemType(typ):
			callID := strings.TrimSpace(item.Get("call_id").String())
			if callID == "" {
				stats.DroppedToolItems++
				changed = true
				continue
			}
			if _, ok := outputs[callID]; !ok {
				stats.DroppedToolItems++
				changed = true
				continue
			}
		case zhipuToolOutputItemType(typ):
			callID := strings.TrimSpace(item.Get("call_id").String())
			if callID == "" {
				stats.DroppedToolItems++
				changed = true
				continue
			}
			if _, ok := calls[callID]; !ok {
				stats.DroppedToolItems++
				changed = true
				continue
			}
		}
		raw := item.Raw
		if value := item.Get("encrypted_content"); value.Exists() && value.Type != gjson.Null && value.String() != "" {
			stripped, err := sjson.DeleteBytes([]byte(raw), "encrypted_content")
			if err != nil {
				return nil, false
			}
			raw = string(stripped)
			changed = true
		}
		kept = append(kept, json.RawMessage(raw))
	}
	if len(kept) == 0 {
		// Nothing portable survives, so there is no conversation to replay.
		return nil, false
	}

	out := body
	if changed {
		raw, err := json.Marshal(kept)
		if err != nil {
			return nil, false
		}
		out, err = sjson.SetRawBytes(out, "input", raw)
		if err != nil {
			return nil, false
		}
	}
	if serverHeld {
		for _, field := range zhipuServerHeldHistoryFields {
			stripped, err := sjson.DeleteBytes(out, field)
			if err != nil {
				return nil, false
			}
			out = stripped
		}
		stats.DroppedServerHistory = true
		changed = true
	}
	out = zhipuStripEncryptedInclude(out)
	if !changed {
		return nil, true
	}
	stats.Body = out
	return stats, true
}

// zhipuSanitizedBody returns the body to replay, falling back to the original
// when no sanitization was needed.
func (f *zhipuDeepSeekFallback) zhipuSanitizedBody(body []byte) []byte {
	if f == nil || f.sanitize == nil || len(f.sanitize.Body) == 0 {
		return body
	}
	return f.sanitize.Body
}
