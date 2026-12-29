package normalizer

import (
	"errors"
	"fmt"
	"maps"
	"strings"
)

const compactPrefix = "This session is being continued from a previous conversation"
const interruptPrefix = "[Request interrupted"

func claudeBlocks(v any) []any {
	if s, ok := v.(string); ok {
		return []any{map[string]any{"type": "text", "text": s}}
	}
	return arr(v)
}

func claudeFirstText(bs []any) string {
	for _, b := range bs {
		m := obj(b)
		if str(m, "type") == "text" {
			return str(m, "text")
		}
	}
	return ""
}

func synthetic(s string) bool {
	for _, p := range []string{"<command-message>", "<command-name>", "<command-args>", "<local-command-stdout>", "<local-command-stderr>", "<task-notification>", "<system-reminder>", interruptPrefix} {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func (w *claudeWork) userContent(bs []any, at any) []map[string]any {
	out := []map[string]any{}
	for _, b := range bs {
		m := obj(b)
		typ := str(m, "type")
		switch typ {
		case "text":
			out = append(out, map[string]any{"type": "text", "text": text(m["text"], maxTextBytes, "CLAUDE IMPORTER")})
		case "image":
			out = append(out, map[string]any{"type": "image", "source": omittedBinary})
		case "tool_result":
			w.resolve(m, at)
		default:
			out = append(out, map[string]any{"type": orUnknown(typ)})
		}
	}
	return out
}

func final(messages []map[string]any, status string) any {
	if status != "completed" && status != "failed" {
		return nil
	}
	var last map[string]any
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i]["kind"] == "text" && messages[i]["text"] != "" {
			last = messages[i]
			break
		}
	}
	if last == nil {
		return nil
	}
	same := []string{}
	for _, m := range messages {
		if text, ok := m["text"].(string); ok && m["kind"] == "text" && m["id"] == last["id"] && text != "" {
			same = append(same, text)
		}
	}
	if len(same) > 1 {
		c := maps.Clone(last)
		c["text"] = strings.Join(same, "\n")
		return c
	}
	return last
}

// Only the open turn needs the tool index. Resolved results update the
// corresponding trajectory entry in place, even in a mixed user message.
type claudeWork struct {
	Turn
	pending map[string]map[string]any
	stop    string
}

func (w *claudeWork) observe(event map[string]any) {
	if w.ID == "" {
		w.Turn = newTurn(str(event, "uuid"))
	}
	if stamp, ok := event["timestamp"].(string); ok {
		if w.StartedAt == nil {
			w.StartedAt = stamp
		}
		w.CompletedAt = stamp
	}
}

func (w *claudeWork) resolve(result map[string]any, at any) {
	id := str(result, "tool_use_id")
	tool := w.pending[id]
	if tool == nil {
		return
	}
	delete(w.pending, id)
	tool["status"] = "completed"
	if result["is_error"] == true {
		tool["status"] = "error"
	}
	switch content := result["content"].(type) {
	case string:
		tool["result"] = text(content, 64*1024, "CLAUDE IMPORTER")
	case []any:
		var parts []string
		for _, item := range content {
			block := obj(item)
			if block["type"] == "text" {
				parts = append(parts, str(block, "text"))
			}
		}
		tool["result"] = text(strings.Join(parts, "\n"), 64*1024, "CLAUDE IMPORTER")
	}
	tool["duration_ms"] = elapsedMS(tool["requested_at"], at)
}

func elapsedMS(start, end any) any {
	from, to := TimestampMS(start, -1), TimestampMS(end, -1)
	if from < 0 || to < from {
		return nil
	}
	return to - from
}

func (w *claudeWork) assistant(event, msg map[string]any) {
	w.observe(event)
	if stop := str(msg, "stop_reason"); stop != "" {
		w.stop = stop
	}
	for _, raw := range claudeBlocks(msg["content"]) {
		block := obj(raw)
		switch kind := str(block, "type"); kind {
		case "thinking", "text":
			w.AssistantMessages = append(w.AssistantMessages, map[string]any{
				"id": event["uuid"], "api_message_id": msg["id"], "kind": kind,
				"text": text(block[kind], maxTextBytes, "CLAUDE IMPORTER"),
			})
		case "tool_use":
			w.requestTool(block, event["timestamp"])
		}
	}
}

func (w *claudeWork) requestTool(block map[string]any, at any) {
	input := deep(block["input"], 0, "CLAUDE IMPORTER")
	tool := map[string]any{
		"id": block["id"], "type": "tool_use", "tool": orUnknown(str(block, "name")),
		"status": "pending", "requested_at": at, "duration_ms": nil, "input": input, "result": nil,
	}
	if w.pending == nil {
		w.pending = make(map[string]map[string]any)
	}
	w.pending[str(block, "id")] = tool
	w.Trajectory = append(w.Trajectory, tool)
}

func (w *claudeWork) responded() bool {
	return w.stop != "" || len(w.AssistantMessages) > 0 || len(w.Trajectory) > 0
}

func (w *claudeWork) finish(turns []Turn, last bool) []Turn {
	if len(w.UserMessages) == 0 && !w.responded() {
		*w = claudeWork{}
		return turns
	}
	switch w.stop {
	case "end_turn", "stop_sequence":
		w.Status = "completed"
	case "refusal", "max_tokens", "model_context_window_exceeded":
		w.Status = "failed"
	default:
		w.Status = "interrupted"
		if last || !w.responded() {
			w.Status = "in_flight"
		}
	}
	w.DurationMS = elapsedMS(w.StartedAt, w.CompletedAt)
	w.FinalAnswer = final(w.AssistantMessages, w.Status)
	turns = append(turns, w.Turn)
	*w = claudeWork{}
	return turns
}

type claudeHistory struct {
	current     claudeWork
	turns       []Turn
	compactions []any
}

func (h *claudeHistory) user(event, msg map[string]any) {
	w := &h.current
	blocks := claudeBlocks(msg["content"])
	content := w.userContent(blocks, event["timestamp"])
	if len(content) == 0 {
		if w.ID != "" {
			w.observe(event)
		}
		return
	}
	first := strings.TrimSpace(claudeFirstText(blocks))
	if strings.HasPrefix(first, compactPrefix) {
		h.turns = w.finish(h.turns, false)
		h.compactions = append(h.compactions, map[string]any{"id": event["uuid"], "timestamp": event["timestamp"]})
		return
	}
	if w.responded() {
		h.turns = w.finish(h.turns, false)
	}
	w.observe(event)
	w.UserMessages = append(w.UserMessages, map[string]any{"id": event["uuid"], "synthetic": synthetic(first), "content": content})
}

// NormalizeClaude maps raw getSessionInfo/getSessionMessages payloads, never on-disk files.
func NormalizeClaude(info map[string]any, messages []any) (Transcript, error) {
	if len(messages) > 50000 {
		return Transcript{}, errors.New("claude session exceeds the 50000-message import limit")
	}
	h := claudeHistory{turns: []Turn{}, compactions: []any{}}
	var model any
	systemCount := 0
	for i, raw := range messages {
		event := obj(raw)
		if event["parent_agent_id"] != nil {
			continue
		}
		if event["type"] == "system" {
			systemCount++
			continue
		}
		msg := obj(event["message"])
		if msg == nil || str(event, "uuid") == "" {
			return Transcript{}, fmt.Errorf("claude contract drift: missing message or uuid at index %d", i)
		}
		switch event["type"] {
		case "user":
			h.user(event, msg)
		case "assistant":
			if name := str(msg, "model"); name != "" && name != "<synthetic>" {
				model = name
			}
			h.current.assistant(event, msg)
		default:
			return Transcript{}, fmt.Errorf("claude contract drift: unknown message type at index %d", i)
		}
	}
	turns := h.current.finish(h.turns, true)
	link(turns)
	session := map[string]any{
		"id": info["sessionId"], "summary": text(info["summary"], 4*1024, "CLAUDE IMPORTER"),
		"cwd": info["cwd"], "git_branch": info["gitBranch"], "created_at": info["createdAt"],
		"last_modified": info["lastModified"], "model": model, "compactions": h.compactions,
		"compaction_detection": "summary-prefix-best-effort", "opaque_system_markers": systemCount,
	}
	return Transcript{1, SourceClaude, capture(), session, turns}, nil
}
