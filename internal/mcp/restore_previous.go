package mcp

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Gentleman-Programming/engram/v3/internal/agentops"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerRestorePrevious(srv *server.MCPServer, s *store.Store, allowlist map[string]bool, queue *writeQueue) {
	if !shouldRegister("mem_restore_previous", allowlist) {
		return
	}
	srv.AddTool(mcp.NewTool("mem_restore_previous",
		mcp.WithDescription("Atomically roll back a consolidation survivor owned by expected_project by soft-deleting the survivor and restoring its soft-deleted source observations. Preview by default without writes; repeat exact arguments with confirm=true and the opaque preview fingerprint. Drift refuses without writes and returns a replacement plan. Admin profile only."),
		mcp.WithDeferLoading(true),
		mcp.WithTitleAnnotation("Restore Previous Consolidation Sources"),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
		mcp.WithNumber("survivor_id", mcp.Required(), mcp.Description("Positive exact integer ID of the live consolidation survivor observation")),
		mcp.WithString("expected_project", mcp.Required(), mcp.Description("Explicit expected canonical owner of survivor and sources")),
		mcp.WithBoolean("confirm", mcp.Description("Default false: preview only; true requires the preview fingerprint")),
		mcp.WithString("fingerprint", mcp.Description("Opaque preview fingerprint, required when confirm=true")),
	), queuedWriteHandler(queue, handleRestorePrevious(s)))
}

func restorePreviousToolError(code string, err error, plan *store.RestorePreviousPlan) *mcp.CallToolResult {
	body := map[string]any{"error": map[string]string{"code": code, "message": err.Error()}}
	if plan != nil {
		body["plan"] = agentops.RestorePreviousPlanJSON(plan)
	}
	raw, marshalErr := json.Marshal(body)
	if marshalErr != nil {
		return mcp.NewToolResultError("Failed to encode restore refusal: " + marshalErr.Error())
	}
	return mcp.NewToolResultError(string(raw))
}

func handleRestorePrevious(s *store.Store) server.ToolHandlerFunc {
	return func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		params, err := agentops.ParseRestorePrevious(req.GetArguments())
		if err != nil {
			return restorePreviousToolError("invalid_arguments", err, nil), nil
		}
		result, err := s.RestorePrevious(params)
		if err != nil {
			code := "restore_refused"
			var plan *store.RestorePreviousPlan
			switch {
			case errors.Is(err, store.ErrRestoreFingerprintMismatch):
				code = "fingerprint_mismatch"
				if result != nil {
					plan = result.Plan
				}
			case errors.Is(err, store.ErrObservationProjectMismatch):
				code = "project_mismatch"
			case errors.Is(err, store.ErrExpectedProjectRequired):
				code = "invalid_arguments"
			}
			return restorePreviousToolError(code, err, plan), nil
		}
		body := map[string]any{"status": "preview", "plan": agentops.RestorePreviousPlanJSON(result.Plan)}
		if result.SoftDeletedSurvivorID > 0 {
			body["status"] = "restored"
			body["soft_deleted_survivor_id"] = result.SoftDeletedSurvivorID
			body["restored_sources"] = result.RestoredSources
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return mcp.NewToolResultError("Failed to encode restore result; do not retry an uncertain write: " + err.Error()), nil
		}
		return mcp.NewToolResultText(string(raw)), nil
	}
}
