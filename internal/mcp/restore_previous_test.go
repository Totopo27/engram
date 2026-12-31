package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/server"
)

func callRestoreRPC(t *testing.T, srv *server.MCPServer, args map[string]any) (bool, map[string]any) {
	t.Helper()
	wire, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "mem_restore_previous",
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
	var resp struct {
		Error  any `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error != nil || len(resp.Result.Content) != 1 {
		t.Fatalf("unexpected RPC response: %s", raw)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &body); err != nil {
		t.Fatalf("invalid JSON %q: %v", resp.Result.Content[0].Text, err)
	}
	return resp.Result.IsError, body
}

func seedRestoreMCP(t *testing.T) (*store.Store, *server.MCPServer, int64, []int64) {
	t.Helper()
	s := newMCPTestStore(t)
	if err := s.CreateSession("res-s", "engram", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatal(err)
	}
	id1, err := s.AddObservation(store.AddObservationParams{SessionID: "res-s", Project: "engram", Scope: "project", Type: "decision", Title: "One", Content: "first"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := s.AddObservation(store.AddObservationParams{SessionID: "res-s", Project: "engram", Scope: "project", Type: "decision", Title: "Two", Content: "second"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.ConsolidateObservations(store.ConsolidateParams{IDs: []int64{id1, id2}})
	if err != nil {
		t.Fatal(err)
	}
	cons, err := s.ConsolidateObservations(store.ConsolidateParams{IDs: []int64{id1, id2}, Confirm: true, Fingerprint: plan.Plan.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	return s, NewServerWithTools(s, ResolveTools("admin")), cons.Survivor.ID, []int64{id1, id2}
}

func TestRestorePrevious_MCP(t *testing.T) {
	s, srv, survivorID, srcIDs := seedRestoreMCP(t)

	// Must live in ProfileAdmin, NOT ProfileAgent.
	if srv.ListTools()["mem_restore_previous"] == nil {
		t.Fatal("admin profile missing mem_restore_previous")
	}
	if NewServerWithTools(s, ResolveTools("agent")).ListTools()["mem_restore_previous"] != nil {
		t.Fatal("agent profile must not expose mem_restore_previous")
	}

	// Invalid arguments.
	isErr, body := callRestoreRPC(t, srv, map[string]any{"survivor_id": 0, "expected_project": "engram"})
	if !isErr || body["error"].(map[string]any)["code"] != "invalid_arguments" {
		t.Fatalf("expected invalid_arguments, got isErr=%v body=%+v", isErr, body)
	}

	// Preview.
	isErr, prev := callRestoreRPC(t, srv, map[string]any{"survivor_id": survivorID, "expected_project": "engram"})
	if isErr || prev["status"] != "preview" {
		t.Fatalf("preview failed: isErr=%v body=%+v", isErr, prev)
	}
	fp := prev["plan"].(map[string]any)["fingerprint"].(string)

	// Wrong expected_project.
	isErr, mismatch := callRestoreRPC(t, srv, map[string]any{"survivor_id": survivorID, "expected_project": "other"})
	if !isErr || mismatch["error"].(map[string]any)["code"] != "project_mismatch" {
		t.Fatalf("expected project_mismatch, got isErr=%v body=%+v", isErr, mismatch)
	}

	// Confirm.
	isErr, res := callRestoreRPC(t, srv, map[string]any{"survivor_id": survivorID, "expected_project": "engram", "confirm": true, "fingerprint": fp})
	if isErr || res["status"] != "restored" {
		t.Fatalf("confirm failed: isErr=%v body=%+v", isErr, res)
	}
	for _, id := range srcIDs {
		if _, err := s.GetObservation(id); err != nil {
			t.Fatalf("source %d should be live: %v", id, err)
		}
	}
	if _, err := s.GetObservation(survivorID); err == nil {
		t.Fatalf("survivor %d should be soft-deleted", survivorID)
	}
}
