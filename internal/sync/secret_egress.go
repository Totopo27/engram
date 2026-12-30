package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/secrets"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// SecretEgressBlockedError is returned when secret scanning holds back every
// outbound entity in an export chunk. It never contains raw secret values.
type SecretEgressBlockedError struct {
	HeldSessions     int
	HeldObservations int
	HeldPrompts      int
	HeldMutations    int
	Detectors        []string
}

func (e *SecretEgressBlockedError) Error() string {
	dets := strings.Join(e.Detectors, ", ")
	if dets == "" {
		dets = "unknown"
	}
	return fmt.Sprintf(
		"secret egress blocked: held back %d session(s), %d observation(s), %d prompt(s), %d mutation(s) (detectors: %s); run 'engram scrub' to redact local secrets",
		e.HeldSessions, e.HeldObservations, e.HeldPrompts, e.HeldMutations, dets,
	)
}

type secretHoldSummary struct {
	sessions     int
	observations int
	prompts      int
	mutations    int
	detectors    map[string]struct{}
}

func newSecretHoldSummary() secretHoldSummary {
	return secretHoldSummary{detectors: make(map[string]struct{})}
}

func (h *secretHoldSummary) record(names []string) {
	for _, n := range names {
		if n != "" {
			h.detectors[n] = struct{}{}
		}
	}
}

func (h secretHoldSummary) total() int {
	return h.sessions + h.observations + h.prompts + h.mutations
}

func (h secretHoldSummary) detectorList() []string {
	if len(h.detectors) == 0 {
		return nil
	}
	out := make([]string, 0, len(h.detectors))
	for k := range h.detectors {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (h secretHoldSummary) applyToResult(res *SyncResult) {
	if res == nil || h.total() == 0 {
		return
	}
	res.HeldSessions = h.sessions
	res.HeldObservations = h.observations
	res.HeldPrompts = h.prompts
	res.HeldMutations = h.mutations
	res.HeldDetectors = h.detectorList()
}

func (h secretHoldSummary) toError() *SecretEgressBlockedError {
	return &SecretEgressBlockedError{
		HeldSessions:     h.sessions,
		HeldObservations: h.observations,
		HeldPrompts:      h.prompts,
		HeldMutations:    h.mutations,
		Detectors:        h.detectorList(),
	}
}

func scanEntityJSON(ctx context.Context, scanner secrets.Scanner, entity any) ([]secrets.Finding, error) {
	raw, err := json.Marshal(entity)
	if err != nil {
		return nil, err
	}
	return secrets.ScanJSON(ctx, scanner, raw)
}

func normalizeHeldKey(entity, key string) string {
	// Session IDs are byte-exact; non-session keys are trimmed like chunkcodec.
	if entity == store.SyncEntitySession {
		return key
	}
	return strings.TrimSpace(key)
}

func resolveMutationHeldKey(mut store.SyncMutation) string {
	if key := normalizeHeldKey(mut.Entity, mut.EntityKey); key != "" {
		return key
	}
	var fields struct {
		ID     string `json:"id"`
		SyncID string `json:"sync_id"`
	}
	if err := decodeSyncPayloadForProject([]byte(mut.Payload), &fields); err != nil {
		return ""
	}
	if mut.Entity == store.SyncEntitySession {
		return fields.ID
	}
	return strings.TrimSpace(fields.SyncID)
}

// filterChunkForSecrets scans outbound chunk entities (all JSON-serialized fields,
// plus every mutation including op=delete) and removes any record containing
// detected secrets along with dependent records that would orphan FKs.
// Retroactive sweeps ensure a held mutation also drops its corresponding typed
// struct and dependents. It fails closed if scanner is nil or returns an error.
func filterChunkForSecrets(ctx context.Context, scanner secrets.Scanner, chunk *ChunkData, mutationSeqs []int64) (secretHoldSummary, []int64, error) {
	if scanner == nil {
		return secretHoldSummary{}, nil, errors.New("secret scanner is nil")
	}
	held := newSecretHoldSummary()
	if chunk == nil {
		return held, nil, nil
	}

	heldSessionIDs := make(map[string]bool)
	heldObsSyncIDs := make(map[string]bool)
	heldPromptSyncIDs := make(map[string]bool)

	keptSessions := make([]store.Session, 0, len(chunk.Sessions))
	for _, s := range chunk.Sessions {
		findings, err := scanEntityJSON(ctx, scanner, s)
		if err != nil {
			return secretHoldSummary{}, nil, fmt.Errorf("secret scan session %q: %w", s.ID, err)
		}
		if len(findings) > 0 {
			held.sessions++
			held.record(secrets.DetectorNames(findings))
			heldSessionIDs[s.ID] = true
			continue
		}
		keptSessions = append(keptSessions, s)
	}
	if len(keptSessions) != len(chunk.Sessions) {
		chunk.Sessions = keptSessions
	}

	keptObs := make([]store.Observation, 0, len(chunk.Observations))
	for _, obs := range chunk.Observations {
		syncID := strings.TrimSpace(obs.SyncID)
		if heldSessionIDs[obs.SessionID] {
			held.observations++
			if syncID != "" {
				heldObsSyncIDs[syncID] = true
			}
			continue
		}
		findings, err := scanEntityJSON(ctx, scanner, obs)
		if err != nil {
			return secretHoldSummary{}, nil, fmt.Errorf("secret scan observation %q: %w", syncID, err)
		}
		if len(findings) > 0 {
			held.observations++
			held.record(secrets.DetectorNames(findings))
			if syncID != "" {
				heldObsSyncIDs[syncID] = true
			}
			continue
		}
		keptObs = append(keptObs, obs)
	}
	if len(keptObs) != len(chunk.Observations) {
		chunk.Observations = keptObs
	}

	keptPrompts := make([]store.Prompt, 0, len(chunk.Prompts))
	for _, p := range chunk.Prompts {
		syncID := strings.TrimSpace(p.SyncID)
		if heldSessionIDs[p.SessionID] {
			held.prompts++
			if syncID != "" {
				heldPromptSyncIDs[syncID] = true
			}
			continue
		}
		findings, err := scanEntityJSON(ctx, scanner, p)
		if err != nil {
			return secretHoldSummary{}, nil, fmt.Errorf("secret scan prompt %q: %w", syncID, err)
		}
		if len(findings) > 0 {
			held.prompts++
			held.record(secrets.DetectorNames(findings))
			if syncID != "" {
				heldPromptSyncIDs[syncID] = true
			}
			continue
		}
		keptPrompts = append(keptPrompts, p)
	}
	if len(keptPrompts) != len(chunk.Prompts) {
		chunk.Prompts = keptPrompts
	}

	seqsAligned := len(mutationSeqs) == len(chunk.Mutations)
	var keptSeqs []int64
	if seqsAligned {
		keptSeqs = make([]int64, 0, len(mutationSeqs))
	} else {
		keptSeqs = mutationSeqs
	}

	addedHold := false
	keptMutations := make([]store.SyncMutation, 0, len(chunk.Mutations))
	for i, mut := range chunk.Mutations {
		normKey := resolveMutationHeldKey(mut)
		drop := false

		// Always scan every mutation payload including op=delete.
		findings, err := secrets.ScanJSON(ctx, scanner, []byte(mut.Payload))
		if err != nil {
			return secretHoldSummary{}, nil, fmt.Errorf("secret scan mutation seq %d: %w", mut.Seq, err)
		}
		if len(findings) > 0 {
			drop = true
			held.record(secrets.DetectorNames(findings))
			switch mut.Entity {
			case store.SyncEntitySession:
				if normKey != "" && !heldSessionIDs[normKey] {
					heldSessionIDs[normKey] = true
					addedHold = true
				}
			case store.SyncEntityObservation:
				if normKey != "" && !heldObsSyncIDs[normKey] {
					heldObsSyncIDs[normKey] = true
					addedHold = true
				}
			case store.SyncEntityPrompt:
				if normKey != "" && !heldPromptSyncIDs[normKey] {
					heldPromptSyncIDs[normKey] = true
					addedHold = true
				}
			}
		}

		if !drop {
			if isHeldMutation(mut, normKey, heldSessionIDs, heldObsSyncIDs, heldPromptSyncIDs) {
				drop = true
			}
		}
		if drop {
			held.mutations++
			continue
		}
		keptMutations = append(keptMutations, mut)
		if seqsAligned {
			keptSeqs = append(keptSeqs, mutationSeqs[i])
		}
	}
	if len(keptMutations) != len(chunk.Mutations) {
		chunk.Mutations = keptMutations
	}

	// Retroactive fixed-point cascade: if a mutation hold added any newly held
	// session/observation/prompt ID, strip matching typed structs and dependents.
	for addedHold {
		addedHold = false

		if len(chunk.Sessions) > 0 {
			rem := make([]store.Session, 0, len(chunk.Sessions))
			for _, s := range chunk.Sessions {
				if heldSessionIDs[s.ID] {
					held.sessions++
					continue
				}
				rem = append(rem, s)
			}
			if len(rem) != len(chunk.Sessions) {
				chunk.Sessions = rem
			}
		}

		if len(chunk.Observations) > 0 {
			rem := make([]store.Observation, 0, len(chunk.Observations))
			for _, obs := range chunk.Observations {
				syncID := strings.TrimSpace(obs.SyncID)
				if heldSessionIDs[obs.SessionID] || (syncID != "" && heldObsSyncIDs[syncID]) {
					held.observations++
					if syncID != "" && !heldObsSyncIDs[syncID] {
						heldObsSyncIDs[syncID] = true
						addedHold = true
					}
					continue
				}
				rem = append(rem, obs)
			}
			if len(rem) != len(chunk.Observations) {
				chunk.Observations = rem
			}
		}

		if len(chunk.Prompts) > 0 {
			rem := make([]store.Prompt, 0, len(chunk.Prompts))
			for _, p := range chunk.Prompts {
				syncID := strings.TrimSpace(p.SyncID)
				if heldSessionIDs[p.SessionID] || (syncID != "" && heldPromptSyncIDs[syncID]) {
					held.prompts++
					if syncID != "" && !heldPromptSyncIDs[syncID] {
						heldPromptSyncIDs[syncID] = true
						addedHold = true
					}
					continue
				}
				rem = append(rem, p)
			}
			if len(rem) != len(chunk.Prompts) {
				chunk.Prompts = rem
			}
		}

		if len(chunk.Mutations) > 0 {
			remMuts := make([]store.SyncMutation, 0, len(chunk.Mutations))
			var remSeqs []int64
			if seqsAligned {
				remSeqs = make([]int64, 0, len(keptSeqs))
			}
			for i, mut := range chunk.Mutations {
				normKey := resolveMutationHeldKey(mut)
				if isHeldMutation(mut, normKey, heldSessionIDs, heldObsSyncIDs, heldPromptSyncIDs) {
					held.mutations++
					if mut.Entity == store.SyncEntityObservation && normKey != "" && !heldObsSyncIDs[normKey] {
						heldObsSyncIDs[normKey] = true
						addedHold = true
					}
					if mut.Entity == store.SyncEntityPrompt && normKey != "" && !heldPromptSyncIDs[normKey] {
						heldPromptSyncIDs[normKey] = true
						addedHold = true
					}
					continue
				}
				remMuts = append(remMuts, mut)
				if seqsAligned {
					remSeqs = append(remSeqs, keptSeqs[i])
				}
			}
			if len(remMuts) != len(chunk.Mutations) {
				chunk.Mutations = remMuts
				if seqsAligned {
					keptSeqs = remSeqs
				}
			}
		}
	}

	return held, keptSeqs, nil
}

func isHeldMutation(mut store.SyncMutation, normKey string, heldSessionIDs, heldObsSyncIDs, heldPromptSyncIDs map[string]bool) bool {
	switch mut.Entity {
	case store.SyncEntitySession:
		if heldSessionIDs[normKey] {
			return true
		}
	case store.SyncEntityObservation:
		if heldObsSyncIDs[normKey] {
			return true
		}
	case store.SyncEntityPrompt:
		if heldPromptSyncIDs[normKey] {
			return true
		}
	}
	if mut.Op != store.SyncOpDelete {
		return referencesHeldEntity(mut, heldSessionIDs, heldObsSyncIDs)
	}
	return false
}

func referencesHeldEntity(mut store.SyncMutation, heldSessionIDs, heldObsSyncIDs map[string]bool) bool {
	if len(heldSessionIDs) == 0 && len(heldObsSyncIDs) == 0 {
		return false
	}
	var fields struct {
		SessionID string `json:"session_id"`
		SourceID  string `json:"source_id"`
		TargetID  string `json:"target_id"`
	}
	if err := decodeSyncPayloadForProject([]byte(mut.Payload), &fields); err != nil {
		return false
	}
	if fields.SessionID != "" && heldSessionIDs[fields.SessionID] {
		return true
	}
	if mut.Entity == store.SyncEntityRelation {
		sourceID := strings.TrimSpace(fields.SourceID)
		targetID := strings.TrimSpace(fields.TargetID)
		return (sourceID != "" && heldObsSyncIDs[sourceID]) || (targetID != "" && heldObsSyncIDs[targetID])
	}
	return false
}
