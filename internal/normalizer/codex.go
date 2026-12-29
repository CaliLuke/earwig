package normalizer

import (
	"errors"
	"fmt"
)

// CodexTime converts app-server Unix seconds to milliseconds. The existing
// canonical fixtures and some importers already supply millisecond values.
func CodexTime(v any) any {
	if v == nil {
		return nil
	}
	ms := TimestampMS(v, 0)
	if ms > 0 && ms < 100_000_000_000 {
		return ms * 1000
	}
	return ms
}

func codexUserContent(a []any) []map[string]any {
	o := []map[string]any{}
	for _, v := range a {
		m := obj(v)
		typ := str(m, "type")
		switch typ {
		case "text":
			o = append(o, map[string]any{"type": "text", "text": text(m["text"], maxTextBytes, "CODEX IMPORTER")})
		case "image":
			o = append(o, map[string]any{"type": "image", "detail": m["detail"], "source": omittedBinary})
		case "localImage":
			o = append(o, map[string]any{"type": "localImage", "detail": m["detail"], "path": m["path"]})
		case "skill", "mention":
			o = append(o, map[string]any{"type": typ, "name": m["name"], "path": m["path"]})
		default:
			o = append(o, map[string]any{"type": orUnknown(typ)})
		}
	}
	return o
}

func codexTrajectory(m map[string]any) map[string]any {
	base := map[string]any{"id": m["id"], "type": orUnknown(str(m, "type"))}
	switch str(m, "type") {
	case "commandExecution":
		base["status"] = m["status"]
		base["command"] = RedactCommand(m["command"], "CODEX IMPORTER")
		base["cwd"] = m["cwd"]
		base["duration_ms"] = m["durationMs"]
		base["exit_code"] = m["exitCode"]
		base["output"] = text(m["aggregatedOutput"], 64*1024, "CODEX IMPORTER")
	case "fileChange":
		base["status"] = m["status"]
		base["changes"] = deep(m["changes"], 0, "CODEX IMPORTER")
	case "mcpToolCall", "dynamicToolCall":
		base["status"] = m["status"]
		base["tool"] = m["tool"]
		base["duration_ms"] = m["durationMs"]
		base["arguments"] = deep(m["arguments"], 0, "CODEX IMPORTER")
		if m["type"] == "mcpToolCall" {
			base["server"] = m["server"]
			base["result"] = deep(m["result"], 0, "CODEX IMPORTER")
			base["error"] = deep(m["error"], 0, "CODEX IMPORTER")
		} else {
			base["namespace"] = m["namespace"]
			base["success"] = m["success"]
			if output := m["contentItems"]; output != nil {
				base["result"] = deep(output, 0, "CODEX IMPORTER")
			}
		}
	case "collabAgentToolCall":
		base["status"] = m["status"]
		base["tool"] = m["tool"]
		base["model"] = m["model"]
		base["receiver_thread_ids"] = m["receiverThreadIds"]
		base["prompt"] = text(m["prompt"], 64*1024, "CODEX IMPORTER")
	case "subAgentActivity":
		base["kind"] = m["kind"]
		base["agent_thread_id"] = m["agentThreadId"]
	case "webSearch":
		base["query"] = text(m["query"], 16*1024, "CODEX IMPORTER")
	case "plan":
		base["text"] = text(m["text"], 64*1024, "CODEX IMPORTER")
	case "imageView":
		base["path"] = m["path"]
	case "imageGeneration":
		base["status"] = m["status"]
		base["saved_path"] = m["savedPath"]
	case "contextCompaction", "enteredReviewMode", "exitedReviewMode", "sleep":
		base["status"] = m["status"]
	default:
		return obj(deep(m, 0, "CODEX IMPORTER"))
	}
	return base
}

func codexTurn(t map[string]any) (Turn, error) {
	items, ok := t["items"].([]any)
	if !ok || str(t, "id") == "" || str(t, "status") == "" {
		return Turn{}, errors.New("expected id, status and items")
	}
	turnError := deep(t["error"], 0, "CODEX IMPORTER")
	turn := newTurn(str(t, "id"))
	turn.Status = str(t, "status")
	turn.Error = &turnError
	turn.StartedAt = CodexTime(t["startedAt"])
	turn.CompletedAt = CodexTime(t["completedAt"])
	turn.DurationMS = t["durationMs"]
	if turn.Status == "inProgress" {
		turn.Status = "in_flight"
	}
	for _, item := range items {
		m := obj(item)
		switch str(m, "type") {
		case "":
			return Turn{}, errors.New("missing item type")
		case "userMessage":
			turn.UserMessages = append(turn.UserMessages, map[string]any{
				"id": m["id"], "content": codexUserContent(arr(m["content"])),
			})
		case "agentMessage":
			message := map[string]any{
				"id": m["id"], "phase": m["phase"], "text": text(m["text"], maxTextBytes, "CODEX IMPORTER"),
			}
			turn.AssistantMessages = append(turn.AssistantMessages, message)
			if message["phase"] == "final_answer" {
				turn.FinalAnswer = message
			}
		default:
			turn.Trajectory = append(turn.Trajectory, codexTrajectory(m))
		}
	}
	if turn.FinalAnswer == nil && turn.Status == "completed" && len(turn.AssistantMessages) > 0 {
		turn.FinalAnswer = turn.AssistantMessages[len(turn.AssistantMessages)-1]
	}
	return turn, nil
}

// NormalizeCodex maps a thread/read result from codex app-server.
func NormalizeCodex(thread map[string]any) (Transcript, error) {
	raw, ok := thread["turns"].([]any)
	if !ok || str(thread, "id") == "" {
		return Transcript{}, errors.New("codex app-server contract drift: expected thread id and turns")
	}
	turns := make([]Turn, len(raw))
	for i, t := range raw {
		turn, err := codexTurn(obj(t))
		if err != nil {
			return Transcript{}, fmt.Errorf("codex app-server contract drift: turn %d: %w", i, err)
		}
		turns[i] = turn
	}
	link(turns)
	updatedAt := thread["updatedAt"]
	if updatedAt == nil {
		updatedAt = thread["updated_at"]
	}
	session := map[string]any{
		"id": thread["id"], "session_id": thread["sessionId"], "name": thread["name"],
		"preview": text(thread["preview"], 4*1024, "CODEX IMPORTER"), "cwd": thread["cwd"],
		"source": thread["source"], "model_provider": thread["modelProvider"],
		"cli_version": thread["cliVersion"], "status": thread["status"],
		"created_at": CodexTime(thread["createdAt"]), "updated_at": CodexTime(updatedAt),
		"forked_from_id": thread["forkedFromId"], "parent_thread_id": thread["parentThreadId"],
	}
	return Transcript{1, SourceCodex, capture(), session, turns}, nil
}
