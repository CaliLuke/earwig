package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/CaliLuke/earwig/internal/normalizer"
)

// A sweep asks for one page or thread at a time. Keep just one request
// outstanding and consume notifications while waiting for its response.
type CodexClient struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	next   int
	input  *json.Encoder
	output *bufio.Scanner
	close  func()
}

func StartCodex(ctx context.Context, cwd string) (*CodexClient, error) {
	lifetime, cancel := context.WithCancel(ctx)
	cmd := processCommand(lifetime, "codex", "app-server", "--listen", "stdio://")
	cmd.Dir = cwd
	// Resolve the override from the caller, before app-server starts in HOME.
	if home := os.Getenv("CODEX_HOME"); home != "" && !filepath.IsAbs(home) {
		absolute, err := filepath.Abs(home)
		if err != nil {
			cancel()
			return nil, err
		}
		cmd.Env = append(cmd.Environ(), "CODEX_HOME="+absolute)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	client := &CodexClient{
		cmd:    cmd,
		input:  json.NewEncoder(in),
		output: bufio.NewScanner(out),
		close: sync.OnceFunc(func() {
			cancel()
			_ = cmd.Wait()
		}),
	}
	client.output.Buffer(nil, 128<<20)
	params := map[string]any{"clientInfo": map[string]string{"name": "earwig", "title": "earwig", "version": "1"}}
	if err := client.request(ctx, "initialize", params, &struct{}{}); err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

func (c *CodexClient) Close() { c.close() }

func (c *CodexClient) request(ctx context.Context, method string, params, result any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The same deadline covers blocked writes and reads. A timed-out stream
	// cannot be reused safely because the server may still be replying.
	stop := context.AfterFunc(ctx, c.Close)
	defer stop()

	c.next++
	err := c.input.Encode(map[string]any{"method": method, "id": c.next, "params": params})
	if err == nil {
		err = c.receive(result)
	}
	if err == nil && method == "initialize" {
		err = c.input.Encode(map[string]any{"method": "initialized", "params": struct{}{}})
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		if _, ok := errors.AsType[*codexRPCError](err); !ok {
			err = fmt.Errorf("%w: %w", ErrCodexTransport, err)
		}
		return fmt.Errorf("codex app-server %s: %w", method, err)
	}
	return nil
}

func (c *CodexClient) receive(result any) error {
	for c.output.Scan() {
		var response struct {
			Method string         `json:"method"`
			ID     any            `json:"id"`
			Error  *codexRPCError `json:"error"`
			Result any            `json:"result"`
		}
		// Decode directly into the caller's typed result. Copying a full
		// thread into a RawMessage can temporarily double its memory cost.
		response.Result = result
		if err := json.Unmarshal(c.output.Bytes(), &response); err != nil {
			return fmt.Errorf("invalid response: %w", err)
		}
		if response.Method != "" {
			continue
		}
		if response.ID != float64(c.next) {
			return errors.New("unexpected response id")
		}
		if response.Error != nil {
			return response.Error
		}
		if response.Result == nil {
			return errors.New("empty response")
		}
		return nil
	}
	if err := c.output.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

var ErrCodexTransport = errors.New("codex stream failed")

type codexRPCError struct {
	Message string `json:"message"`
}

func (e *codexRPCError) Error() string { return e.Message }

// Decode and consume a page at a time so a long thread does not require
// holding an additional full copy of the item list.
func codexPages[T any](ctx context.Context, c *CodexClient, method string, params map[string]any, visit func(T) error) error {
	params["limit"] = 100
	seen := map[string]bool{}
	for {
		var page struct {
			Data []T    `json:"data"`
			Next string `json:"nextCursor"`
		}
		if err := c.request(ctx, method, params, &page); err != nil {
			return err
		}
		if page.Data == nil {
			return fmt.Errorf("codex app-server contract drift: %s omitted data", method)
		}
		for _, item := range page.Data {
			if err := visit(item); err != nil {
				return fmt.Errorf("%s: %w", method, err)
			}
		}
		if page.Next == "" {
			return nil
		}
		if seen[page.Next] {
			return fmt.Errorf("codex app-server returned repeated %s cursor", method)
		}
		seen[page.Next] = true
		params["cursor"] = page.Next
	}
}

func (c *CodexClient) List(ctx context.Context) ([]Session, error) {
	type thread struct {
		ID              string `json:"id"`
		CWD             string `json:"cwd"`
		UpdatedAt       any    `json:"updatedAt"`
		LegacyUpdatedAt any    `json:"updated_at"`
	}
	var sessions []Session
	params := map[string]any{"sortKey": "updated_at", "sortDirection": "desc"}
	err := codexPages(ctx, c, "thread/list", params, func(t thread) error {
		if t.UpdatedAt == nil {
			t.UpdatedAt = t.LegacyUpdatedAt
		}
		sessions = append(sessions, Session{ID: t.ID, CWD: t.CWD, LastModified: normalizer.CodexTime(t.UpdatedAt)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

func (c *CodexClient) Read(ctx context.Context, session Session) (normalizer.Transcript, error) {
	if !ValidCodexID(session.ID) {
		return normalizer.Transcript{}, errors.New("invalid Codex thread ID")
	}
	params := map[string]any{"threadId": session.ID, "includeTurns": false}
	var result struct {
		Thread map[string]any `json:"thread"`
	}
	if err := c.request(ctx, "thread/read", params, &result); err != nil {
		return normalizer.Transcript{}, err
	}
	if result.Thread["id"] != session.ID || result.Thread["cwd"] != session.CWD {
		return normalizer.Transcript{}, errors.New("unexpected Codex identity or workspace")
	}
	turns, err := c.readTurns(ctx, session.ID)
	if err != nil {
		return normalizer.Transcript{}, err
	}
	result.Thread["turns"] = turns
	return normalizer.NormalizeCodex(result.Thread)
}

func (c *CodexClient) readTurns(ctx context.Context, id string) ([]any, error) {
	turns := []any{}
	byID := map[string]map[string]any{}
	params := map[string]any{"threadId": id, "itemsView": "notLoaded", "sortDirection": "asc"}
	err := codexPages(ctx, c, "thread/turns/list", params, func(turn map[string]any) error {
		turnID, _ := turn["id"].(string)
		if turnID == "" || byID[turnID] != nil {
			return errors.New("missing or duplicate turn ID")
		}
		turn["items"] = []any{}
		byID[turnID] = turn
		turns = append(turns, turn)
		return nil
	})
	if err != nil || len(turns) == 0 {
		return turns, err
	}
	type entry struct {
		TurnID string         `json:"turnId"`
		Item   map[string]any `json:"item"`
	}
	params = map[string]any{"threadId": id, "sortDirection": "asc"}
	err = codexPages(ctx, c, "thread/items/list", params, func(e entry) error {
		turn := byID[e.TurnID]
		if turn == nil || e.Item == nil {
			return errors.New("missing item or unknown turn ID")
		}
		items, _ := turn["items"].([]any)
		turn["items"] = append(items, e.Item)
		return nil
	})
	return turns, err
}
