package store

import (
	"errors"
	"fmt"
	"strings"
)

const (
	ProvenanceToolVerified   = "tool_verified"
	ProvenanceUserStated     = "user_stated"
	ProvenanceAgentInferred  = "agent_inferred"
	ProvenancePassiveCapture = "passive_capture"
	ProvenanceUnknown        = "unknown"
)

// ValidProvenances is the closed vocabulary for observation evidence provenance.
var ValidProvenances = []string{
	ProvenanceToolVerified,
	ProvenanceUserStated,
	ProvenanceAgentInferred,
	ProvenancePassiveCapture,
	ProvenanceUnknown,
}

// ErrInvalidProvenance indicates an unrecognized observation provenance value.
var ErrInvalidProvenance = errors.New("invalid provenance")

// NormalizeProvenance maps empty input to "unknown" and validates against the closed enum.
func NormalizeProvenance(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ProvenanceUnknown, nil
	}
	return ValidateExplicitProvenance(v)
}

// ValidateExplicitProvenance validates a non-empty provenance string against the closed enum.
func ValidateExplicitProvenance(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	switch v {
	case ProvenanceToolVerified,
		ProvenanceUserStated,
		ProvenanceAgentInferred,
		ProvenancePassiveCapture,
		ProvenanceUnknown:
		return v, nil
	default:
		return "", fmt.Errorf("%w %q: must be one of: tool_verified, user_stated, agent_inferred, passive_capture, unknown", ErrInvalidProvenance, raw)
	}
}

// IsProvenanceDowngrade reports whether an inferred or passively captured
// observation would supersede a tool-verified observation.
func IsProvenanceDowngrade(sourceProv, targetProv string) bool {
	return (sourceProv == ProvenanceAgentInferred || sourceProv == ProvenancePassiveCapture) &&
		targetProv == ProvenanceToolVerified
}

// ProvenanceDowngradeWarning checks persisted provenance for sourceSyncID -> targetSyncID.
func (s *Store) ProvenanceDowngradeWarning(sourceSyncID, targetSyncID string) bool {
	if sourceSyncID == "" || targetSyncID == "" {
		return false
	}
	var srcProv, dstProv string
	_ = s.db.QueryRow(`SELECT ifnull(nullif(provenance, ''), 'unknown') FROM observations WHERE sync_id = ?`, sourceSyncID).Scan(&srcProv)
	_ = s.db.QueryRow(`SELECT ifnull(nullif(provenance, ''), 'unknown') FROM observations WHERE sync_id = ?`, targetSyncID).Scan(&dstProv)
	return IsProvenanceDowngrade(srcProv, dstProv)
}
