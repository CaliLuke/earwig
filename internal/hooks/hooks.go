// Package hooks is the only package allowed to change Claude settings.
package hooks

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/CaliLuke/earwig/internal/config"
)

const ManagedArgument = "--managed-by-earwig"

var events = []string{"PreCompact", "Stop", "SessionEnd"}

func SettingsPath() string {
	return filepath.Join(config.ClaudeDir(), "settings.json")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func hookGroup(binary string) (map[string]any, error) {
	command := shellQuote(binary) + " hook claude " + ManagedArgument
	// Claude may run in another shell and from a different project directory.
	if path := os.Getenv("EARWIG_CONFIG"); path != "" {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve EARWIG_CONFIG: %w", err)
		}
		command = "EARWIG_CONFIG=" + shellQuote(absolute) + " " + command
	}
	return map[string]any{
		"hooks": []any{map[string]any{
			"type":    "command",
			"command": command,
		}},
	}, nil
}

func Preview(binary string) (string, error) {
	group, err := hookGroup(binary)
	if err != nil {
		return "", err
	}
	h := map[string]any{}
	for _, event := range events {
		h[event] = []any{group}
	}
	b, e := json.MarshalIndent(map[string]any{"hooks": h}, "", "  ")
	return string(b), e
}

func Install(binary string) error { return updateSettings(SettingsPath(), binary) }
func Remove() error               { return updateSettings(SettingsPath(), "") }

type Input struct {
	SessionID string `json:"session_id"`
	CWD       string `json:"cwd"`
}

// ReadInput reads the documented Claude hook JSON payload. Both fields remain
// data, never shell-expanded commands. Older payloads may omit cwd.
func ReadInput(r io.Reader) (Input, error) {
	var input Input
	if err := json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&input); err != nil {
		return Input{}, fmt.Errorf("read Claude hook input: %w", err)
	}
	if input.SessionID == "" {
		return Input{}, fmt.Errorf("claude hook input omitted session_id")
	}
	if input.CWD != "" && !filepath.IsAbs(input.CWD) {
		return Input{}, fmt.Errorf("claude hook cwd must be absolute")
	}
	return input, nil
}

func isManagedCommand(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || m["type"] != "command" {
		return false
	}
	c, _ := m["command"].(string)
	if strings.HasSuffix(c, " hook claude "+ManagedArgument) {
		return true
	}
	// Only the old, exact quoted Earwig executable form lacked the marker.
	quoted, ok := strings.CutSuffix(c, ` sweep --provider claude --session "$CLAUDE_SESSION_ID"`)
	if !ok {
		return false
	}
	binary, err := strconv.Unquote(quoted)
	return err == nil && filepath.Base(binary) == "earwig"
}

func editHooks(raw []byte, binary string) ([]byte, error) {
	if raw == nil && binary == "" {
		return nil, nil
	}
	if raw == nil {
		raw = []byte("{}")
	}
	hooks, err := split(raw, '{')
	if err != nil {
		return nil, err
	}
	var replacement []byte
	if binary != "" {
		group, groupErr := hookGroup(binary)
		if groupErr != nil {
			return nil, groupErr
		}
		replacement, err = json.Marshal(group)
		if err != nil {
			return nil, err
		}
	}
	before := len(hooks.items)
	for _, event := range events {
		if err = hooks.field(event, func(value []byte) ([]byte, error) { return editGroups(value, replacement) }); err != nil {
			return nil, err
		}
	}
	if before > 0 && len(hooks.items) == 0 {
		return nil, nil
	}
	return hooks.bytes(), nil
}

func editGroups(raw, replacement []byte) ([]byte, error) {
	if raw == nil && replacement == nil {
		return nil, nil
	}
	if raw == nil {
		raw = []byte("[]")
	}
	groups, err := split(raw, '[')
	if err != nil {
		return nil, err
	}
	before := len(groups.items)
	kept := groups.items[:0]
	for _, item := range groups.items {
		group, err := split(item.value, '{')
		if err != nil {
			return nil, err
		}
		removeGroup := false
		err = group.field("hooks", func(commands []byte) ([]byte, error) {
			filtered, empty, filterErr := filterCommands(commands)
			removeGroup = empty
			return filtered, filterErr
		})
		if err != nil {
			return nil, err
		}
		if !removeGroup {
			item.value = group.bytes()
			kept = append(kept, item)
		}
	}
	groups.items = kept
	if replacement != nil {
		groups.append("", replacement)
	}
	if before > 0 && len(groups.items) == 0 {
		return nil, nil
	}
	return groups.bytes(), nil
}

func filterCommands(raw []byte) ([]byte, bool, error) {
	if raw == nil {
		return nil, false, nil
	}
	commands, err := split(raw, '[')
	if err != nil {
		return nil, false, err
	}
	count := len(commands.items)
	commands.items = slices.DeleteFunc(commands.items, func(cmd member) bool {
		var entry map[string]any
		return json.Unmarshal(cmd.value, &entry) == nil && isManagedCommand(entry)
	})
	return commands.bytes(), count > 0 && len(commands.items) == 0, nil
}
