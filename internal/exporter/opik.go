package exporter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/CaliLuke/earwig/internal/normalizer"
	"github.com/CaliLuke/earwig/internal/spool"
)

type Opik struct {
	URL         string
	ProjectName string
	Client      *http.Client
}

func (o Opik) Name() string { return "opik" }

func (o Opik) Endpoint() string { return strings.TrimRight(o.URL, "/") }

func (o Opik) TargetKey() string {
	if ValidateOpikURL(o.URL) != nil {
		return ""
	}
	return o.Endpoint() + "\x1f" + o.projectName()
}

func (o Opik) projectName() string {
	if o.ProjectName != "" {
		return o.ProjectName
	}
	return "earwig"
}

func (o Opik) httpClient(timeout time.Duration) *http.Client {
	var client http.Client
	if o.Client != nil {
		client = *o.Client
	} else {
		client.Timeout = timeout
	}
	previousRedirectCheck := client.CheckRedirect
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if err := ValidateOpikURL(request.URL.String()); err != nil {
			return fmt.Errorf("reject Opik redirect: %w", err)
		}
		if request.Method != via[0].Method {
			return fmt.Errorf("reject Opik redirect changing %s to %s", via[0].Method, request.Method)
		}
		if previousRedirectCheck != nil {
			return previousRedirectCheck(request, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}
	return &client
}

func ValidateOpikURL(raw string) error {
	u, e := url.Parse(raw)
	if e != nil {
		return fmt.Errorf("invalid exporter URL")
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return fmt.Errorf("exporter URL must not contain a query or fragment")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("exporter URL must be HTTP(S)")
	}
	if u.User != nil {
		return fmt.Errorf("exporter URL must not contain credentials")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("exporter URL must contain a host")
	}
	return nil
}

const tracesPath = "/api/v1/private/traces"

func (o Opik) Publish(ctx context.Context, store *spool.Spool, row spool.Row) error {
	if err := ValidateOpikURL(o.URL); err != nil {
		return err
	}
	return store.PublishOpik(row.TraceUUID, o.Endpoint(), func() (bool, error) {
		return o.sendTrace(ctx, row)
	})
}

// Only a rejected create proves that this attempt never reached Opik.
// A conflict already establishes a remote trace, even when PATCH fails.
func (o Opik) sendTrace(ctx context.Context, row spool.Row) (rejected bool, err error) {
	var p spool.TurnPayload
	if err = json.Unmarshal([]byte(row.Payload), &p); err != nil {
		return true, permanentError{fmt.Errorf("invalid spooled turn payload: %w", err)}
	}
	update := mapTurnPayload(p, row)
	update["project_name"] = o.projectName()
	// Names and tags belong to the reviewer once the trace is created.
	create := maps.Clone(update)
	create["id"] = row.TraceUUID
	create["name"] = providerTraceName(row.Provider)
	create["start_time"] = time.UnixMilli(row.StartedMS).UTC().Format(time.RFC3339Nano)
	create["tags"] = []string{"auto-checkpoint", "inbox", row.Provider, row.Status}
	client := o.httpClient(15 * time.Second)
	status, _, err := o.request(ctx, client, http.MethodPost, tracesPath, create)
	conflict := status == http.StatusConflict
	if err == nil && conflict {
		status, _, err = o.request(ctx, client, http.MethodPatch, tracesPath+"/"+url.PathEscape(row.TraceUUID), update)
	}
	if err != nil {
		return false, err
	}
	if status >= 200 && status < 300 {
		return false, nil
	}
	err = fmt.Errorf("Opik export: HTTP %d %s", status, http.StatusText(status))
	switch status {
	case http.StatusConflict:
		return false, permanentError{fmt.Errorf("Opik trace %s belongs to a different project; configure opik_project to match the project that already owns the trace", row.TraceUUID)}
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return !conflict, permanentError{err}
	default:
		// Rate limits, outages and authentication failures affect the target,
		// so stop this sweep and retry instead of quarantining every row.
		return false, err
	}
}

func (o Opik) request(ctx context.Context, client *http.Client, method, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.Endpoint()+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		// net/http can embed a raw redirect Location in errors. Only persist
		// known diagnostics, never server-supplied URLs or response bodies.
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, context.DeadlineExceeded
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return 0, nil, fmt.Errorf("Opik connection refused")
		}
		return 0, nil, fmt.Errorf("Opik %s request failed, check the endpoint, TLS and redirects", method)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 200 && res.StatusCode < 300 && strings.HasPrefix(strings.ToLower(res.Header.Get("Content-Type")), "text/html") {
		return 0, nil, fmt.Errorf("unexpected HTML response from Opik, check opik_url and authentication")
	}
	// Drain small write responses for connection reuse. Only prune consumes the body.
	limit := int64(4096)
	if method == http.MethodGet && res.StatusCode == http.StatusOK {
		limit = 64 << 20
	}
	response, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if int64(len(response)) > limit {
		if method == http.MethodGet && res.StatusCode == http.StatusOK {
			return 0, nil, fmt.Errorf("Opik retention response exceeds %d bytes", limit)
		}
		response = response[:limit]
	}
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, fmt.Errorf("incomplete Opik response")
	}
	return res.StatusCode, response, nil
}

// CheckRetention never contacts a historical destination without permission.
// Keep traces sent elsewhere even if the current server has an untagged copy.
func (o Opik) CheckRetention(receipts []spool.OpikReceipt) (map[string]bool, error) {
	if len(receipts) == 0 {
		return nil, nil
	}
	endpoint := o.Endpoint()
	keep := make(map[string]bool)
	for _, receipt := range receipts {
		if receipt.Pending || (receipt.Endpoint != "" && receipt.Endpoint != endpoint) {
			keep[receipt.TraceID] = true
		}
	}
	var ids []string
	for _, receipt := range receipts {
		if !keep[receipt.TraceID] {
			ids = append(ids, receipt.TraceID)
		}
	}
	if len(ids) == 0 {
		return keep, nil
	}
	if o.URL == "" {
		return nil, fmt.Errorf("opik_url is required to verify retention tags")
	}
	remote, err := o.ProtectedTraceIDs(ids)
	if err != nil {
		return nil, err
	}
	maps.Copy(keep, remote)
	return keep, nil
}

// ProtectedTraceIDs returns traces curated upstream with a retention tag.
// Prune treats lookup failures as fatal so local evidence is never deleted
// when upstream retention state cannot be verified.
func (o Opik) ProtectedTraceIDs(ids []string) (map[string]bool, error) {
	if err := ValidateOpikURL(o.URL); err != nil {
		return nil, err
	}
	client := o.httpClient(15 * time.Second)
	protected := map[string]bool{}
	for _, id := range ids {
		status, body, err := o.request(context.Background(), client, http.MethodGet, tracesPath+"/"+url.PathEscape(id), nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("Opik retention lookup %s: HTTP %d %s", id, status, http.StatusText(status))
		}
		var trace struct {
			ID   string   `json:"id"`
			Tags []string `json:"tags"`
		}
		if err = json.Unmarshal(body, &trace); err != nil {
			return nil, fmt.Errorf("Opik retention lookup %s: malformed trace", id)
		}
		if trace.ID != id {
			return nil, fmt.Errorf("Opik retention lookup %s: trace ID mismatch", id)
		}
		if trace.Tags == nil {
			return nil, fmt.Errorf("Opik retention lookup %s: missing tags", id)
		}
		for _, tag := range trace.Tags {
			if strings.EqualFold(tag, "kept") || strings.EqualFold(tag, "promoted") {
				protected[id] = true
				break
			}
		}
	}
	return protected, nil
}

func mapTurnPayload(p spool.TurnPayload, row spool.Row) map[string]any {
	metadata := map[string]any{
		"source":                  p.Source,
		"source_session":          p.Session,
		"source_turn_id":          p.Turn.ID,
		"source_turn_status":      p.Turn.Status,
		"duration_ms":             p.Turn.DurationMS,
		"trajectory":              p.Turn.Trajectory,
		"following_user_messages": p.Turn.FollowingUserMessages,
		"capture":                 p.Capture,
		"error":                   p.Turn.Error,
		"captured_at_ms":          row.CapturedMS,
	}

	return map[string]any{
		"thread_id": row.SessionID,
		"end_time":  time.UnixMilli(row.CompletedMS).UTC().Format(time.RFC3339Nano),
		"source":    "sdk",
		"input":     map[string]any{"user_messages": p.Turn.UserMessages},
		"output":    map[string]any{"assistant_messages": p.Turn.AssistantMessages, "final_answer": p.Turn.FinalAnswer},
		"metadata":  metadata,
	}
}

func providerTraceName(provider string) string {
	if provider == normalizer.SourceCodex {
		return "codex-turn"
	}
	if provider == normalizer.SourceClaude {
		return "claude-turn"
	}
	return "earwig-turn"
}
