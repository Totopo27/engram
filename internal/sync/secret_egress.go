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

// filterChunkForSecrets scans outbound chunk entities and removes any record
// containing detected secrets (plus dependent records that would orphan FKs).
// It fails closed if scanner is nil or returns an error.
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
		summary := ""
		if s.Summary != nil {
			summary = *s.Summary
		}
		findings, err := scanner.Scan(ctx, summary)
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
		if heldSessionIDs[obs.SessionID] {
			held.observations++
			if obs.SyncID != "" {
				heldObsSyncIDs[obs.SyncID] = true
			}
			continue
		}
		titleFindings, err := scanner.Scan(ctx, obs.Title)
		if err != nil {
			return secretHoldSummary{}, nil, fmt.Errorf("secret scan observation %q title: %w", obs.SyncID, err)
		}
		contentFindings, err := scanner.Scan(ctx, obs.Content)
		if err != nil {
			return secretHoldSummary{}, nil, fmt.Errorf("secret scan observation %q content: %w", obs.SyncID, err)
		}
		if len(titleFindings) > 0 || len(contentFindings) > 0 {
			held.observations++
			held.record(secrets.DetectorNames(append(titleFindings, contentFindings...)))
			if obs.SyncID != "" {
				heldObsSyncIDs[obs.SyncID] = true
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
		if heldSessionIDs[p.SessionID] {
			held.prompts++
			if p.SyncID != "" {
				heldPromptSyncIDs[p.SyncID] = true
			}
			continue
		}
		findings, err := scanner.Scan(ctx, p.Content)
		if err != nil {
			return secretHoldSummary{}, nil, fmt.Errorf("secret scan prompt %q: %w", p.SyncID, err)
		}
		if len(findings) > 0 {
			held.prompts++
			held.record(secrets.DetectorNames(findings))
			if p.SyncID != "" {
				heldPromptSyncIDs[p.SyncID] = true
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
	keptMutations := make([]store.SyncMutation, 0, len(chunk.Mutations))
	for i, mut := range chunk.Mutations {
		drop := false
		if mut.Entity == store.SyncEntitySession && heldSessionIDs[mut.EntityKey] {
			drop = true
		} else if mut.Entity == store.SyncEntityObservation && heldObsSyncIDs[mut.EntityKey] {
			drop = true
		} else if mut.Entity == store.SyncEntityPrompt && heldPromptSyncIDs[mut.EntityKey] {
			drop = true
		} else if mut.Op != store.SyncOpDelete {
			if referencesHeldEntity(mut, heldSessionIDs, heldObsSyncIDs) {
				drop = true
			} else {
				findings, err := secrets.ScanJSON(ctx, scanner, []byte(mut.Payload))
				if err != nil {
					return secretHoldSummary{}, nil, fmt.Errorf("secret scan mutation seq %d: %w", mut.Seq, err)
				}
				if len(findings) > 0 {
					drop = true
					held.record(secrets.DetectorNames(findings))
				}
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

	return held, keptSeqs, nil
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
	if err := json.Unmarshal([]byte(mut.Payload), &fields); err != nil {
		return false
	}
	if fields.SessionID != "" && heldSessionIDs[fields.SessionID] {
		return true
	}
	if mut.Entity == store.SyncEntityRelation {
		return heldObsSyncIDs[fields.SourceID] || heldObsSyncIDs[fields.TargetID]
	}
	return false
}
