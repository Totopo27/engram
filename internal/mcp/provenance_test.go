package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestProvenanceMCPHandlersAndDowngradeWarning(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("s-mcp-prov", "engram", "/tmp/engram"); err != nil {
		t.Fatal(err)
	}
	cfg := MCPConfig{DefaultProject: "engram"}
	activity := NewSessionActivity(time.Hour)
	ctx := context.Background()

	save := handleSave(s, cfg, activity)
	update := handleUpdate(s, cfg)
	getObs := handleGetObservation(s, cfg, activity)
	compare := handleCompare(s, activity)
	judge := handleJudge(s, activity)
	judgeMany := handleJudgeMany(s, activity)
	passive := handleCapturePassive(s, cfg, activity)

	call := func(h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := h(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
		if err != nil {
			t.Fatalf("handler err: %v", err)
		}
		return res
	}
	textOf := func(res *mcp.CallToolResult) string {
		t.Helper()
		if len(res.Content) == 0 {
			return ""
		}
		tc, ok := res.Content[0].(mcp.TextContent)
		if !ok {
			t.Fatalf("unexpected content %#v", res.Content[0])
		}
		return tc.Text
	}

	// Reject invalid enum on mem_save without mutating store.
	badRes := call(save, map[string]any{
		"title":      "Bad prov",
		"content":    "Should fail.",
		"project":    "engram",
		"session_id": "s-mcp-prov",
		"provenance": "verified_trust_me",
	})
	if !badRes.IsError {
		t.Fatalf("expected error for invalid provenance, got %s", textOf(badRes))
	}

	// Save tool_verified and agent_inferred observations.
	resA := call(save, map[string]any{
		"title":      "Verified database choice",
		"content":    "Confirmed via integration test run.",
		"type":       "decision",
		"project":    "engram",
		"session_id": "s-mcp-prov",
		"provenance": "tool_verified",
	})
	if resA.IsError {
		t.Fatalf("save tool_verified failed: %s", textOf(resA))
	}
	var envA map[string]any
	if err := json.Unmarshal([]byte(textOf(resA)), &envA); err != nil {
		t.Fatal(err)
	}
	idVerified := int64(envA["id"].(float64))

	resB := call(save, map[string]any{
		"title":      "Inferred cache guess",
		"content":    "Unverified speculation.",
		"type":       "decision",
		"project":    "engram",
		"session_id": "s-mcp-prov",
		"provenance": "agent_inferred",
	})
	if resB.IsError {
		t.Fatalf("save agent_inferred failed: %s", textOf(resB))
	}
	var envB map[string]any
	if err := json.Unmarshal([]byte(textOf(resB)), &envB); err != nil {
		t.Fatal(err)
	}
	idInferred := int64(envB["id"].(float64))

	// Update provenance rejects invalid enum, succeeds on valid enum.
	badUpd := call(update, map[string]any{
		"id":               float64(idInferred),
		"expected_project": "engram",
		"provenance":       "invalid_value",
	})
	if !badUpd.IsError {
		t.Fatalf("expected update error for invalid provenance, got %s", textOf(badUpd))
	}
	okUpd := call(update, map[string]any{
		"id":               float64(idInferred),
		"expected_project": "engram",
		"provenance":       "user_stated",
	})
	if okUpd.IsError {
		t.Fatalf("valid update failed: %s", textOf(okUpd))
	}
	backUpd := call(update, map[string]any{
		"id":               float64(idInferred),
		"expected_project": "engram",
		"provenance":       "agent_inferred",
	})
	if backUpd.IsError {
		t.Fatalf("update back to agent_inferred failed: %s", textOf(backUpd))
	}

	// mem_capture_passive auto-tags passive_capture.
	passRes := call(passive, map[string]any{
		"session_id": "s-mcp-prov",
		"source":     "test",
		"content":    "## Key Learnings:\n- Passive MCP provenance must be auto tagged",
	})
	if passRes.IsError {
		t.Fatalf("passive capture failed: %s", textOf(passRes))
	}
	hits, err := s.SearchContext(ctx, "Passive MCP provenance", store.SearchOptions{Project: "engram", Limit: 5, MatchMode: "all"})
	if err != nil || len(hits) != 1 || hits[0].Provenance != store.ProvenancePassiveCapture {
		t.Fatalf("passive capture provenance mismatch: %+v err=%v", hits, err)
	}
	idPassive := hits[0].ID

	// mem_get_observation exposes provenance when != unknown.
	getRes := call(getObs, map[string]any{"id": float64(idVerified)})
	if getRes.IsError || !strings.Contains(textOf(getRes), "tool_verified") {
		t.Fatalf("mem_get_observation missing tool_verified: %s", textOf(getRes))
	}

	// mem_compare returns provenance and sets downgrade_warning on agent_inferred supersedes tool_verified.
	cmpRes := call(compare, map[string]any{
		"memory_id_a": float64(idInferred),
		"memory_id_b": float64(idVerified),
		"relation":    "supersedes",
		"confidence":  0.9,
		"reasoning":   "Testing downgrade warning",
	})
	if cmpRes.IsError {
		t.Fatalf("mem_compare failed: %s", textOf(cmpRes))
	}
	var cmpEnv map[string]any
	if err := json.Unmarshal([]byte(textOf(cmpRes)), &cmpEnv); err != nil {
		t.Fatal(err)
	}
	if cmpEnv["downgrade_warning"] != true || cmpEnv["source_provenance"] != "agent_inferred" || cmpEnv["target_provenance"] != "tool_verified" {
		t.Fatalf("unexpected compare envelope: %#v", cmpEnv)
	}

	// mem_compare without downgrade omits downgrade_warning.
	cmpSafe := call(compare, map[string]any{
		"memory_id_a": float64(idVerified),
		"memory_id_b": float64(idInferred),
		"relation":    "supersedes",
		"confidence":  0.9,
		"reasoning":   "Verified superseding inferred",
	})
	if cmpSafe.IsError {
		t.Fatalf("mem_compare safe failed: %s", textOf(cmpSafe))
	}
	var safeEnv map[string]any
	if err := json.Unmarshal([]byte(textOf(cmpSafe)), &safeEnv); err != nil {
		t.Fatal(err)
	}
	if _, hasWarn := safeEnv["downgrade_warning"]; hasWarn {
		t.Fatalf("unexpected downgrade_warning on upgrade: %#v", safeEnv)
	}

	// mem_judge & mem_judge_many emit downgrade_warning on passive_capture superseding tool_verified.
	obsVerified, err := s.GetObservation(idVerified)
	if err != nil {
		t.Fatal(err)
	}
	obsPassive, err := s.GetObservation(idPassive)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.SaveRelation(store.SaveRelationParams{
		SyncID:   "rel-prov-test",
		SourceID: obsPassive.SyncID,
		TargetID: obsVerified.SyncID,
	})
	if err != nil {
		t.Fatal(err)
	}
	judgeRes := call(judge, map[string]any{
		"judgment_id": pending.SyncID,
		"relation":    "supersedes",
		"reason":      "Checking judge warning",
	})
	if judgeRes.IsError {
		t.Fatalf("mem_judge failed: %s", textOf(judgeRes))
	}
	var judgeEnv map[string]any
	if err := json.Unmarshal([]byte(textOf(judgeRes)), &judgeEnv); err != nil {
		t.Fatal(err)
	}
	if judgeEnv["downgrade_warning"] != true {
		t.Fatalf("expected downgrade_warning=true in mem_judge, got %#v", judgeEnv)
	}

	manyRes := call(judgeMany, map[string]any{
		"judgments": []any{
			map[string]any{
				"judgment_id": pending.SyncID,
				"relation":    "supersedes",
				"reason":      "Checking judge_many forwarding",
			},
		},
	})
	if manyRes.IsError {
		t.Fatalf("mem_judge_many failed: %s", textOf(manyRes))
	}
	var manyEnv map[string]any
	if err := json.Unmarshal([]byte(textOf(manyRes)), &manyEnv); err != nil {
		t.Fatal(err)
	}
	outcomes := manyEnv["outcomes"].([]any)
	firstOutcome := outcomes[0].(map[string]any)
	if firstOutcome["downgrade_warning"] != true {
		t.Fatalf("expected downgrade_warning=true in mem_judge_many outcome, got %#v", firstOutcome)
	}

	// Verify core profile stays strictly at 6 tools and log schema bytes.
	coreTools := NewServerWithTools(s, ProfileCore).ListTools()
	if len(coreTools) != 6 {
		t.Fatalf("core profile tool count = %d, want 6", len(coreTools))
	}
	saveSchema, _ := json.Marshal(coreTools["mem_save"].Tool.InputSchema)
	t.Logf("core profile tools=%d mem_save schema_bytes=%d", len(coreTools), len(saveSchema))
}
