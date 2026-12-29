package normalizer

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

type ompWork struct {
	id                        string
	started, ended            any
	users, assist, trajectory []map[string]any
	tools                     map[string]int
	stop, errorMessage        string
}

func newOMPWork() *ompWork {
	return &ompWork{
		users:      []map[string]any{},
		assist:     []map[string]any{},
		trajectory: []map[string]any{},
		tools:      map[string]int{},
	}
}

func (work *ompWork) observe(entry map[string]any) {
	if work.id == "" {
		work.id = str(entry, "id")
	}
	if timestamp, ok := entry["timestamp"].(string); ok {
		if work.started == nil {
			work.started = timestamp
		}
		work.ended = timestamp
	}
}

func (work *ompWork) hasResponse() bool {
	return work.stop != "" || work.errorMessage != "" || len(work.assist)+len(work.trajectory) > 0
}

func (work *ompWork) status(last bool) string {
	switch work.stop {
	case "stop":
		return "completed"
	case "aborted":
		return "interrupted"
	case "length", "contentFilter", "error":
		return "failed"
	}
	if work.errorMessage != "" {
		return "failed"
	}
	if last {
		return "in_flight"
	}
	return "interrupted"
}

func (work *ompWork) done(last bool) Turn {
	status := work.status(last)
	var errorValue *any
	if work.errorMessage != "" {
		var value any = work.errorMessage
		errorValue = &value
	}
	return Turn{
		ID: work.id, Status: status, StartedAt: work.started, CompletedAt: work.ended,
		DurationMS: elapsedMS(work.started, work.ended), UserMessages: work.users,
		AssistantMessages: work.assist, FinalAnswer: final(work.assist, status),
		Trajectory: work.trajectory, FollowingUserMessages: []map[string]any{}, Error: errorValue,
	}
}

func ompActiveEntries(entries []any) ([]map[string]any, error) {
	byID := make(map[string]map[string]any, len(entries))
	leafID := ""
	for _, value := range entries {
		entry := obj(value)
		if id := str(entry, "id"); id != "" {
			byID[id] = entry
			leafID = id
		}
	}
	path := make([]map[string]any, 0, len(byID))
	// Only the active branch must be intact. Mark visited entries in the
	// local index so a cycle cannot yield a partial transcript.
	for leafID != "" {
		entry, found := byID[leafID]
		if !found {
			return nil, errors.New("missing parent in active OMP branch")
		}
		if entry == nil {
			return nil, errors.New("cycle in active OMP branch")
		}
		byID[leafID] = nil
		path = append(path, entry)
		leafID = str(entry, "parentId")
	}
	slices.Reverse(path)
	return path, nil
}

func ompUserContent(raw any) []map[string]any {
	blocks := arr(raw)
	if prompt, ok := raw.(string); ok {
		blocks = []any{map[string]any{"type": "text", "text": prompt}}
	}
	content := []map[string]any{}
	for _, value := range blocks {
		block := obj(value)
		switch typ := str(block, "type"); typ {
		case "text":
			content = append(content, map[string]any{"type": "text", "text": text(block["text"], maxTextBytes, "OMP IMPORTER")})
		case "image":
			content = append(content, map[string]any{"type": "image", "mime_type": block["mimeType"], "source": omittedBinary})
		default:
			content = append(content, map[string]any{"type": orUnknown(typ)})
		}
	}
	return content
}

func ompToolInput(name string, value any) any {
	decoded := value
	if encoded, ok := value.(string); ok {
		if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
			decoded = encoded
		}
	}
	if command, ok := decoded.(string); ok && name == "bash" {
		return RedactCommand(command, "OMP IMPORTER")
	}
	return deep(decoded, 0, "OMP IMPORTER")
}

func ompToolResult(blocks []any) string {
	parts := []string{}
	for _, value := range blocks {
		block := obj(value)
		switch str(block, "type") {
		case "text":
			parts = append(parts, str(block, "text"))
		case "image":
			parts = append(parts, omittedBinary)
		}
	}
	return text(strings.Join(parts, "\n"), 64*1024, "OMP IMPORTER")
}

func (work *ompWork) assistant(entry, message map[string]any) {
	if stop := str(message, "stopReason"); stop != "" {
		work.stop = stop
	}
	if reason := str(message, "errorMessage"); reason != "" {
		work.errorMessage = reason
	}
	for _, value := range arr(message["content"]) {
		block := obj(value)
		switch kind := str(block, "type"); kind {
		case "thinking", "text":
			work.assist = append(work.assist, map[string]any{
				"id": entry["id"], "kind": kind, "text": text(block[kind], maxTextBytes, "OMP IMPORTER"),
				"provider": message["provider"], "model": message["model"],
			})
		case "toolCall":
			tool := str(block, "name")
			work.tools[str(block, "id")] = len(work.trajectory)
			work.trajectory = append(work.trajectory, map[string]any{
				"id": block["id"], "type": "tool_use", "tool": orUnknown(tool),
				"status": "pending", "requested_at": entry["timestamp"], "duration_ms": nil,
				"input": ompToolInput(tool, block["arguments"]), "result": nil,
			})
		}
	}
}

func (work *ompWork) resolve(entry, message map[string]any) {
	callID := str(message, "toolCallId")
	if index, ok := work.tools[callID]; ok {
		trajectory := work.trajectory[index]
		if message["isError"] == true {
			trajectory["status"] = "error"
		} else {
			trajectory["status"] = "completed"
		}
		trajectory["result"] = ompToolResult(arr(message["content"]))
		trajectory["duration_ms"] = elapsedMS(trajectory["requested_at"], entry["timestamp"])
	}
}

// NormalizeOMP maps the documented OMP session JSONL entry model.
func NormalizeOMP(header map[string]any, entries []any, lastModified int64) (Transcript, error) {
	active, err := ompActiveEntries(entries)
	if err != nil {
		return Transcript{}, err
	}
	var turns []*ompWork
	var current *ompWork
	compactions := []any{}
	model := ""
	modelProvider := ""
	closeTurn := func() {
		if current != nil && (len(current.users) > 0 || current.hasResponse()) {
			turns = append(turns, current)
		}
		current = nil
	}

	for _, entry := range active {
		switch str(entry, "type") {
		case "model_change":
			if changed := str(entry, "model"); changed != "" {
				model = changed
			}
		case "compaction":
			compactions = append(compactions, deep(entry, 0, "OMP IMPORTER"))
		case "custom_message":
			if current == nil {
				continue
			}
			current.observe(entry)
			current.trajectory = append(current.trajectory, map[string]any{
				"id":          entry["id"],
				"type":        "custom_message",
				"custom_type": entry["customType"],
				"content":     text(entry["content"], 64*1024, "OMP IMPORTER"),
				"display":     entry["display"],
			})
		case "message":
			message := obj(entry["message"])
			switch str(message, "role") {
			case "user":
				if current != nil && current.hasResponse() {
					closeTurn()
				}
				if current == nil {
					current = newOMPWork()
				}
				current.observe(entry)
				current.users = append(current.users, map[string]any{
					"id":      entry["id"],
					"content": ompUserContent(message["content"]),
				})
			case "assistant":
				if current == nil {
					current = newOMPWork()
				}
				current.observe(entry)
				if value := str(message, "model"); value != "" {
					model = value
				}
				if value := str(message, "provider"); value != "" {
					modelProvider = value
				}
				current.assistant(entry, message)
			case "toolResult":
				if current == nil {
					continue
				}
				current.observe(entry)
				current.resolve(entry, message)
			}
		}
	}
	closeTurn()

	out := make([]Turn, len(turns))
	for index, turn := range turns {
		out[index] = turn.done(index == len(turns)-1)
	}
	link(out)
	session := map[string]any{
		"id":                     header["id"],
		"name":                   text(header["title"], 4*1024, "OMP IMPORTER"),
		"cwd":                    header["cwd"],
		"created_at":             header["timestamp"],
		"last_modified":          lastModified,
		"version":                header["version"],
		"additional_directories": deep(header["additionalDirectories"], 0, "OMP IMPORTER"),
		"parent_session":         header["parentSession"],
		"model":                  nil,
		"model_provider":         nil,
		"compactions":            compactions,
	}
	if model != "" {
		session["model"] = model
	}
	if modelProvider != "" {
		session["model_provider"] = modelProvider
	}
	return Transcript{1, SourceOMP, capture(), session, out}, nil
}
