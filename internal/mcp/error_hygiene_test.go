package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	mcppkg "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func callMCPToolRaw(t *testing.T, srv *server.MCPServer, name string, args map[string]any) (isErr bool, text string) {
	t.Helper()
	wire, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(srv.HandleMessage(context.Background(), wire))
	if err != nil {
		t.Fatal(err)
	}
	var rpc struct {
		Error  any `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		t.Fatalf("unmarshal rpc for %s: %v\nraw=%s", name, err, raw)
	}
	if rpc.Error != nil {
		t.Fatalf("unexpected protocol error for %s: %v", name, rpc.Error)
	}
	if len(rpc.Result.Content) == 0 {
		t.Fatalf("empty content for %s: %s", name, raw)
	}
	return rpc.Result.IsError, rpc.Result.Content[0].Text
}

func TestErrorHygiene_ClassifyAndSanitize(t *testing.T) {
	t.Run("classify store unavailable", func(t *testing.T) {
		for _, raw := range []string{
			"sql: database is closed",
			"connection is already closed",
			"SQLITE_CORRUPT: database disk image is malformed",
			"SQLITE_IOERR: disk i/o error",
			"SQLITE_CANTOPEN: unable to open database file",
			"SQLITE_READONLY: attempt to write a readonly database",
			"SQLITE_FULL: database or disk is full",
			"no such table: observations",
			"no such column: missing_col",
		} {
			code, retryable, safe := classifyStoreError(errors.New(raw))
			if code != "store_unavailable" || retryable {
				t.Errorf("%q -> code=%q retryable=%v, want store_unavailable false", raw, code, retryable)
			}
			if strings.Contains(safe, "SQLITE_") || strings.Contains(safe, "sql:") || strings.Contains(safe, "observations") || strings.Contains(safe, "missing_col") {
				t.Errorf("%q safe message leaked internals: %q", raw, safe)
			}
		}
		if code, _, _ := classifyStoreError(errors.New("malformed_payload")); code != "" {
			t.Errorf("malformed_payload unexpectedly classified as %q", code)
		}
	})

	t.Run("classify store busy", func(t *testing.T) {
		for _, raw := range []string{"database is locked", "database is busy", "SQLITE_BUSY", "SQLITE_LOCKED"} {
			code, retryable, _ := classifyStoreError(errors.New(raw))
			if code != "store_busy" || !retryable {
				t.Errorf("%q -> code=%q retryable=%v, want store_busy true", raw, code, retryable)
			}
		}
	})

	t.Run("classify context deadline and canceled", func(t *testing.T) {
		code, retryable, _ := classifyStoreError(context.DeadlineExceeded)
		if code != "timeout" || !retryable {
			t.Errorf("DeadlineExceeded -> code=%q retryable=%v", code, retryable)
		}
		code, retryable, _ = classifyStoreError(context.Canceled)
		if code != "request_canceled" || !retryable {
			t.Errorf("Canceled -> code=%q retryable=%v", code, retryable)
		}
	})

	t.Run("classify domain validation", func(t *testing.T) {
		for _, err := range []error{store.ErrFTSQueryTooLarge, store.ErrExpectedProjectRequired} {
			code, retryable, _ := classifyStoreError(err)
			if code != "invalid_arguments" || retryable {
				t.Errorf("%v -> code=%q retryable=%v, want invalid_arguments false", err, code, retryable)
			}
		}
	})

	t.Run("sanitize paths secrets and utf8 truncation", func(t *testing.T) {
		msg := `open C:\Users\alice\AppData\Local\engram\engram.db D:/data/engram.db \\fileserver\share\engram.db /home/bob/.engram/engram.db /Users/bob/Library/engram.db /tmp/foo/bar.db /usr/local/engram /srv/engram/db /data/engram /run/engram.sock failed with Bearer "abc.def.ghi" Basic dXNlcjpwYXNz sk-secretkey123456 ghp_abcdef123456 api_key="mysecret" token='tok123' {"password": "pw123"}; see https://example.com/api and http://localhost:8080; check .engram/config.json`
		sanitized := sanitizeErrorMessage(msg)
		for _, leak := range []string{
			`C:\Users\alice`, `D:/data/engram.db`, `\\fileserver\share`,
			"/home/bob", "/Users/bob", "/tmp/foo", "/usr/local", "/srv/engram", "/data/engram", "/run/engram",
			"abc.def.ghi", "dXNlcjpwYXNz", "sk-secretkey123456", "ghp_abcdef123456", "mysecret", "tok123", "pw123",
		} {
			if strings.Contains(sanitized, leak) {
				t.Errorf("sanitized leaked %q: %s", leak, sanitized)
			}
		}
		for _, keep := range []string{".engram/config.json", "https://example.com/api", "http://localhost:8080"} {
			if !strings.Contains(sanitized, keep) {
				t.Errorf("expected %q to be preserved: %s", keep, sanitized)
			}
		}
		if !strings.Contains(sanitized, "<redacted-path>") || !strings.Contains(sanitized, "<redacted>") {
			t.Errorf("expected redaction markers in %s", sanitized)
		}

		longUTF8 := strings.Repeat("áéíóú🚀", 80) // > 512 bytes
		clipped := sanitizeErrorMessage(longUTF8)
		if !utf8.ValidString(clipped) {
			t.Fatalf("clipped string is invalid UTF-8: %q", clipped)
		}
		if len(clipped) > maxMCPErrorBytes {
			t.Fatalf("len(clipped) = %d > %d", len(clipped), maxMCPErrorBytes)
		}
		prefixed := toolStoreError("Very long error prefix", errors.New(longUTF8))
		if len(callResultText(t, prefixed)) > maxMCPErrorBytes {
			t.Fatalf("toolStoreError exceeded cap: len=%d > %d", len(callResultText(t, prefixed)), maxMCPErrorBytes)
		}
	})
}

func TestLab_MCPErrorHygiene_ToolMatrix(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("eh-sess", "alpha", "/tmp/alpha"); err != nil {
		t.Fatal(err)
	}
	id1, err := s.AddObservation(store.AddObservationParams{
		SessionID: "eh-sess", Project: "alpha", Type: "decision", Title: "Alpha One", Content: "first detail",
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := s.AddObservation(store.AddObservationParams{
		SessionID: "eh-sess", Project: "alpha", Type: "decision", Title: "Alpha Two", Content: "second detail",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(s)

	invalidCases := []struct {
		name string
		args map[string]any
	}{
		{"mem_search", map[string]any{"query": "x", "match_mode": "invalid"}},
		{"mem_search_prompts", map[string]any{"query": ""}},
		{"mem_get_observation", map[string]any{"id": 0}},
		{"mem_timeline", map[string]any{"observation_id": 0}},
		{"mem_review", map[string]any{"action": "bogus"}},
		{"mem_save", map[string]any{"title": "t", "content": ""}},
		{"mem_update", map[string]any{"id": 0, "expected_project": "alpha"}},
		{"mem_delete", map[string]any{"id": 0, "expected_project": "alpha"}},
		{"mem_pin", map[string]any{"id": 0}},
		{"mem_unpin", map[string]any{"id": 0}},
		{"mem_session_summary", map[string]any{"content": "   "}},
		{"mem_capture_passive", map[string]any{"content": "", "project": "alpha"}},
		{"mem_merge_projects", map[string]any{"from": "", "to": "alpha"}},
		{"mem_judge", map[string]any{"judgment_id": "", "relation": "bogus"}},
		{"mem_compare", map[string]any{"memory_id_a": 0, "memory_id_b": id2, "relation": "related", "confidence": 0.5, "reasoning": "x"}},
		{"mem_consolidate", map[string]any{"ids_to_delete": []int64{id1}, "new_title": "t", "new_content": "c", "expected_project": "alpha"}},
		{"mem_session_finalize", map[string]any{"session_id": "", "summary": ""}},
	}

	invalidPass := 0
	misclassified := 0
	leaks := 0

	for _, tc := range invalidCases {
		isErr, text := callMCPToolRaw(t, srv, tc.name, tc.args)
		if !isErr {
			t.Errorf("invalid %s expected IsError=true, got text=%q", tc.name, text)
			continue
		}
		if strings.Contains(text, "store_unavailable") {
			misclassified++
			t.Errorf("invalid %s misclassified as store_unavailable: %s", tc.name, text)
			continue
		}
		if strings.Contains(text, "sql: database is closed") || strings.Contains(text, "SQLITE_") {
			leaks++
			t.Errorf("invalid %s leaked SQL internals: %s", tc.name, text)
			continue
		}
		invalidPass++
	}

	// Close the store to verify every DB-backed tool reports store_unavailable cleanly.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	closedCases := []struct {
		name                      string
		args                      map[string]any
		nestedErr                 bool // mem_consolidate nests {"error":{"code":...}}
		projectResolutionBoundary bool // preserves legacy error_code=project_resolution_failed with cause_code=store_unavailable
	}{
		{"mem_search", map[string]any{"query": "alpha", "all_projects": true}, false, false},
		{"mem_search_prompts", map[string]any{"query": "alpha", "all_projects": true}, false, false},
		{"mem_get_observation", map[string]any{"id": id1, "project": "alpha"}, false, false},
		{"mem_context", map[string]any{"all_projects": true}, false, false},
		{"mem_timeline", map[string]any{"observation_id": id1, "project": "alpha"}, false, true},
		{"mem_list_projects", map[string]any{}, false, false},
		{"mem_stats", map[string]any{}, false, false},
		{"mem_review", map[string]any{"action": "list"}, false, false},
		{"mem_review", map[string]any{"action": "list", "project": "alpha"}, false, false},
		{"mem_review", map[string]any{"action": "mark_reviewed", "observation_id": id1, "project": "alpha"}, false, true},
		{"mem_save", map[string]any{"title": "t", "content": "c", "project": "alpha"}, false, true},
		{"mem_update", map[string]any{"id": id1, "title": "t2", "expected_project": "alpha"}, false, false},
		{"mem_delete", map[string]any{"id": id1, "expected_project": "alpha"}, false, false},
		{"mem_pin", map[string]any{"id": id1}, false, false},
		{"mem_unpin", map[string]any{"id": id1}, false, false},
		{"mem_save_prompt", map[string]any{"content": "hello", "project": "alpha"}, false, false},
		{"mem_session_summary", map[string]any{"content": "summary", "project": "alpha"}, false, true},
		{"mem_session_start", map[string]any{"id": "eh-new", "directory": "/tmp/alpha"}, false, false},
		{"mem_session_end", map[string]any{"id": "eh-sess"}, false, false},
		{"mem_capture_passive", map[string]any{"content": "## Key Learnings:\n- Always validate errors across MCP tools carefully", "session_id": "eh-sess"}, false, true},
		{"mem_merge_projects", map[string]any{"from": "alpha 1", "to": "alpha-1"}, false, false},
		{"mem_judge", map[string]any{"judgment_id": "rel-missing", "relation": "related"}, false, false},
		{"mem_compare", map[string]any{"memory_id_a": id1, "memory_id_b": id2, "relation": "related", "confidence": 0.8, "reasoning": "same"}, false, false},
		{"mem_consolidate", map[string]any{"ids_to_delete": []int64{id1, id2}, "new_title": "m", "new_content": "c", "expected_project": "alpha"}, true, false},
		{"mem_session_finalize", map[string]any{"session_id": "eh-sess", "summary": "done"}, false, false},
	}

	unavailablePass := 0
	for _, tc := range closedCases {
		isErr, text := callMCPToolRaw(t, srv, tc.name, tc.args)
		if !isErr {
			t.Errorf("closed %s expected IsError=true, got text=%q", tc.name, text)
			continue
		}
		lower := strings.ToLower(text)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "try simpler keywords") {
			misclassified++
			t.Errorf("closed %s misclassified as not-found/keyword error: %s", tc.name, text)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(text), &env); err != nil {
			misclassified++
			t.Errorf("closed %s returned non-JSON error: %q", tc.name, text)
			continue
		}
		if tc.projectResolutionBoundary {
			if env["error_code"] != "project_resolution_failed" || env["cause_code"] != "store_unavailable" || env["retryable"] != false || env["recovery_token"] != nil {
				misclassified++
				t.Errorf("closed %s boundary envelope unexpected: %s", tc.name, text)
				continue
			}
			unavailablePass++
			continue
		}
		if strings.Contains(lower, "sql: database is closed") || strings.Contains(text, "SQLITE_") {
			leaks++
			t.Errorf("closed %s leaked SQL internals: %s", tc.name, text)
		}
		var gotCode string
		if tc.nestedErr {
			if inner, ok := env["error"].(map[string]any); ok {
				gotCode, _ = inner["code"].(string)
			}
		} else {
			gotCode, _ = env["error_code"].(string)
			if env["retryable"] != false {
				misclassified++
				t.Errorf("closed %s retryable=%v want false (body=%s)", tc.name, env["retryable"], text)
				continue
			}
		}
		if gotCode != "store_unavailable" {
			misclassified++
			t.Errorf("closed %s code=%q want store_unavailable (body=%s)", tc.name, gotCode, text)
			continue
		}
		unavailablePass++
	}

	t.Logf("LAB_MCP_ERROR_HYGIENE tools_audited=%d invalid_arg_pass=%d/%d unavailable_pass=%d/%d leak_count=%d misclassified_count=%d",
		len(closedCases), invalidPass, len(invalidCases), unavailablePass, len(closedCases), leaks, misclassified)
}

func TestErrorHygiene_WriteQueueStructuredErrors(t *testing.T) {
	t.Run("queue full returns store_busy retryable", func(t *testing.T) {
		q := &writeQueue{jobs: make(chan writeJob, 1)}
		q.jobs <- writeJob{} // fill queue without starting worker
		h := queuedWriteHandler(q, func(context.Context, mcppkg.CallToolRequest) (*mcppkg.CallToolResult, error) {
			return mcppkg.NewToolResultText("ok"), nil
		})
		res, err := h(context.Background(), mcppkg.CallToolRequest{})
		if err != nil || !res.IsError {
			t.Fatalf("expected tool error, got res=%+v err=%v", res, err)
		}
		body := callResultJSON(t, res)
		if body["error_code"] != "store_busy" || body["retryable"] != true {
			t.Fatalf("unexpected queue full envelope: %+v", body)
		}
	})

	t.Run("deadline exceeded returns timeout retryable", func(t *testing.T) {
		q := newWriteQueue(1)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		h := queuedWriteHandler(q, func(context.Context, mcppkg.CallToolRequest) (*mcppkg.CallToolResult, error) {
			return mcppkg.NewToolResultText("ok"), nil
		})
		res, err := h(ctx, mcppkg.CallToolRequest{})
		if err != nil || !res.IsError {
			t.Fatalf("expected tool error, got res=%+v err=%v", res, err)
		}
		body := callResultJSON(t, res)
		if body["error_code"] != "timeout" || body["retryable"] != true {
			t.Fatalf("unexpected timeout envelope: %+v", body)
		}
	})

	t.Run("canceled context returns request_canceled retryable", func(t *testing.T) {
		q := newWriteQueue(1)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h := queuedWriteHandler(q, func(context.Context, mcppkg.CallToolRequest) (*mcppkg.CallToolResult, error) {
			return mcppkg.NewToolResultText("ok"), nil
		})
		res, err := h(ctx, mcppkg.CallToolRequest{})
		if err != nil || !res.IsError {
			t.Fatalf("expected tool error, got res=%+v err=%v", res, err)
		}
		body := callResultJSON(t, res)
		if body["error_code"] != "request_canceled" || body["retryable"] != true {
			t.Fatalf("unexpected canceled envelope: %+v", body)
		}
	})
}

func TestErrorHygiene_DoctorPreservesInvalidCheck(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("eh-doc", "alpha", "/tmp/alpha"); err != nil {
		t.Fatal(err)
	}
	res, err := handleDoctor(s, MCPConfig{DefaultProject: "alpha"})(context.Background(), mcppkg.CallToolRequest{
		Params: mcppkg.CallToolParams{Arguments: map[string]any{"project": "alpha", "check": "nonexistent_check"}},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected doctor error report, got res=%+v err=%v", res, err)
	}
	body := callResultJSON(t, res)
	checks, ok := body["checks"].([]any)
	if !ok || len(checks) != 1 {
		t.Fatalf("unexpected doctor checks: %+v", body)
	}
	first := checks[0].(map[string]any)
	if first["check_id"] != "invalid_check" || first["reason_code"] != "invalid_check" {
		t.Fatalf("invalid_check sentinel lost: %+v", first)
	}
}
