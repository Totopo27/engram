package agentops

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// ParseRestorePrevious validates JSON/MCP arguments for rolling back a consolidation.
func ParseRestorePrevious(args map[string]any) (store.RestorePreviousParams, error) {
	p := store.RestorePreviousParams{}
	for key := range args {
		switch key {
		case "survivor_id", "expected_project", "confirm", "fingerprint":
		default:
			return p, fmt.Errorf("unsupported argument %q", key)
		}
	}
	rawID, ok := args["survivor_id"].(float64)
	if !ok || math.IsNaN(rawID) || math.IsInf(rawID, 0) || rawID < 1 || rawID > 9007199254740991 || rawID != math.Trunc(rawID) {
		return p, errors.New("survivor_id must be a positive exact JSON integer")
	}
	p.SurvivorID = int64(rawID)

	owner, ok := args["expected_project"].(string)
	if !ok || strings.TrimSpace(owner) == "" {
		return p, errors.New("expected_project must be a non-empty string")
	}
	p.ExpectedProject = &owner

	if raw, exists := args["fingerprint"]; exists {
		v, ok := raw.(string)
		if !ok {
			return p, errors.New("fingerprint must be a string")
		}
		p.Fingerprint = v
	}
	if raw, exists := args["confirm"]; exists {
		v, ok := raw.(bool)
		if !ok {
			return p, errors.New("confirm must be a boolean")
		}
		p.Confirm = v
	}
	if p.Confirm && strings.TrimSpace(p.Fingerprint) == "" {
		return p, errors.New("fingerprint is required when confirm is true")
	}
	return p, nil
}

// RestorePreviousPlanJSON projects a RestorePreviousPlan across MCP and HTTP transports.
func RestorePreviousPlanJSON(plan *store.RestorePreviousPlan) map[string]any {
	if plan == nil {
		return nil
	}
	return map[string]any{
		"survivor_id": plan.Survivor.ID,
		"survivor":    plan.Survivor,
		"sources":     plan.Sources,
		"project":     plan.Project,
		"fingerprint": plan.Fingerprint,
	}
}
