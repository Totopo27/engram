package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
)

func callMCPSearch(t *testing.T, srv interface {
	HandleMessage(context.Context, json.RawMessage) mcp.JSONRPCMessage
}, args map[string]any) (resultText string, envelope map[string]any, isErr bool) {
	t.Helper()
	wire, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "mem_search",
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
		t.Fatalf("unmarshal rpc: %v\nraw=%s", err, raw)
	}
	if rpc.Error != nil {
		t.Fatalf("rpc error: %v", rpc.Error)
	}
	if len(rpc.Result.Content) == 0 {
		t.Fatalf("empty MCP content: %s", raw)
	}
	text := rpc.Result.Content[0].Text
	if !rpc.Result.IsError {
		if err := json.Unmarshal([]byte(text), &envelope); err != nil {
			t.Fatalf("unmarshal envelope: %v\ntext=%s", err, text)
		}
		resultText, _ = envelope["result"].(string)
	} else {
		resultText = text
	}
	return resultText, envelope, rpc.Result.IsError
}

func TestSearchSources_MCP(t *testing.T) {
	st := newMCPTestStore(t)
	if err := st.CreateSession("sess-hit", "srcproj", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession("sess-other", "otherproj", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddObservation(store.AddObservationParams{
		SessionID: "sess-hit",
		Project:   "srcproj",
		Type:      "decision",
		Title:     "Force push policy",
		Content:   "Always prefer safe rebase overwrites during branch cleanup.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddPrompt(store.AddPromptParams{
		SessionID: "sess-hit",
		Project:   "srcproj",
		Content:   "Please document --force-with-lease for branch cleanup",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddPrompt(store.AddPromptParams{
		SessionID: "sess-other",
		Project:   "otherproj",
		Content:   "Cross-project distractor --force-with-lease",
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(st)

	t.Run("default omits sources", func(t *testing.T) {
		txt, env, isErr := callMCPSearch(t, srv, map[string]any{
			"query":   "cleanup",
			"project": "srcproj",
		})
		if isErr {
			t.Fatalf("unexpected error: %s", txt)
		}
		if _, has := env["sources"]; has {
			t.Fatalf("default response unexpectedly contains sources: %v", env)
		}
		if strings.Contains(txt, "Source Prompts") {
			t.Fatalf("default response unexpectedly contains Source Prompts header: %s", txt)
		}
	})

	t.Run("obs hits with include_sources legacy", func(t *testing.T) {
		txt, env, isErr := callMCPSearch(t, srv, map[string]any{
			"query":           "cleanup",
			"project":         "srcproj",
			"include_sources": true,
		})
		if isErr {
			t.Fatalf("unexpected error: %s", txt)
		}
		sources, ok := env["sources"].([]any)
		if !ok || len(sources) != 1 {
			t.Fatalf("sources = %#v, want 1 item", env["sources"])
		}
		if !strings.Contains(txt, "## Source Prompts") {
			t.Fatalf("legacy text missing ## Source Prompts: %s", txt)
		}
	})

	t.Run("obs hits with include_sources compact", func(t *testing.T) {
		txt, env, isErr := callMCPSearch(t, srv, map[string]any{
			"query":           "cleanup",
			"project":         "srcproj",
			"response_format": "compact",
			"include_sources": true,
		})
		if isErr {
			t.Fatalf("unexpected error: %s", txt)
		}
		if !strings.Contains(txt, "(+1 source prompts)") {
			t.Fatalf("compact summary missing suffix: %q", txt)
		}
		sources, ok := env["sources"].([]any)
		if !ok || len(sources) != 1 {
			t.Fatalf("sources = %#v, want 1 item", env["sources"])
		}
	})

	t.Run("zero obs rescue legacy", func(t *testing.T) {
		txt, env, isErr := callMCPSearch(t, srv, map[string]any{
			"query":           "--force-with-lease",
			"project":         "srcproj",
			"include_sources": true,
		})
		if isErr {
			t.Fatalf("unexpected error: %s", txt)
		}
		if !strings.Contains(txt, "Found 0 memories and 1 matching source prompts.") || !strings.Contains(txt, "## Source Prompts") {
			t.Fatalf("unexpected zero-obs legacy text: %q", txt)
		}
		results, ok := env["results"].([]any)
		if !ok || len(results) != 0 {
			t.Fatalf("results = %#v, want empty array", env["results"])
		}
		sources, ok := env["sources"].([]any)
		if !ok || len(sources) != 1 {
			t.Fatalf("sources = %#v, want 1 item", env["sources"])
		}
		first := sources[0].(map[string]any)
		if first["match_kind"] != "direct" || first["project"] != "srcproj" {
			t.Fatalf("unexpected rescued source: %#v", first)
		}
	})

	t.Run("zero obs rescue compact", func(t *testing.T) {
		txt, env, isErr := callMCPSearch(t, srv, map[string]any{
			"query":           "--force-with-lease",
			"project":         "srcproj",
			"response_format": "compact",
			"include_sources": true,
		})
		if isErr {
			t.Fatalf("unexpected error: %s", txt)
		}
		if txt != "Found 0 memories and 1 matching source prompts." && !strings.HasPrefix(txt, "Found 0 memories and 1 matching source prompts.") {
			t.Fatalf("unexpected zero-obs compact text: %q", txt)
		}
		results, ok := env["results"].([]any)
		if !ok || len(results) != 0 {
			t.Fatalf("results = %#v, want empty array", env["results"])
		}
		sources, ok := env["sources"].([]any)
		if !ok || len(sources) != 1 {
			t.Fatalf("sources = %#v, want 1 item", env["sources"])
		}
	})

	t.Run("zero obs rescue without include_sources stays unchanged", func(t *testing.T) {
		txt, env, isErr := callMCPSearch(t, srv, map[string]any{
			"query":   "--force-with-lease",
			"project": "srcproj",
		})
		if isErr {
			t.Fatalf("unexpected error: %s", txt)
		}
		if !strings.HasPrefix(txt, `No memories found for: "--force-with-lease"`) {
			t.Fatalf("unexpected text: %q", txt)
		}
		if _, has := env["sources"]; has {
			t.Fatalf("unexpected sources key: %#v", env)
		}
	})
}
