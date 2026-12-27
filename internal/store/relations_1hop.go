package store

import "sort"

// MaxRelationsSummaryTotal bounds total 1-hop neighbors returned by BuildRelationsSummary.
const MaxRelationsSummaryTotal = 10

// RelationNeighbor is a compact 1-hop reference without hydrated content.
type RelationNeighbor struct {
	ID           int64  `json:"id"`
	Title        string `json:"title,omitempty"`
	RelationType string `json:"relation_type"`
}

// RelationsSummary groups bounded 1-hop judged neighbors around one observation.
type RelationsSummary struct {
	SupersededBy  []RelationNeighbor `json:"superseded_by,omitempty"`
	Supersedes    []RelationNeighbor `json:"supersedes,omitempty"`
	ConflictsWith []RelationNeighbor `json:"conflicts_with,omitempty"`
	RelatedIDs    []RelationNeighbor `json:"related_ids,omitempty"`
	Truncated     bool               `json:"truncated,omitempty"`
}

// ActiveSupersededByID returns the highest integer observation ID from active
// judged "supersedes" edges pointing to this observation (AsTarget), or 0.
func ActiveSupersededByID(rels ObservationRelations) int64 {
	var best int64
	for _, r := range rels.AsTarget {
		if r.JudgmentStatus == "judged" && r.Relation == RelationSupersedes && !r.SourceMissing && r.SourceIntID > best {
			best = r.SourceIntID
		}
	}
	return best
}

// BuildRelationsSummary produces a bounded, strictly 1-hop summary of judged
// relations (excluding pending, orphaned, not_conflict, and missing/deleted
// neighbors). Returns nil when empty so callers emit zero extra bytes.
func BuildRelationsSummary(rels ObservationRelations, maxTotal int) *RelationsSummary {
	if maxTotal <= 0 {
		maxTotal = MaxRelationsSummaryTotal
	}
	type key struct {
		relType string
		id      int64
	}
	seen := make(map[key]struct{})
	add := func(dst *[]RelationNeighbor, id int64, title, relType string) {
		if id <= 0 {
			return
		}
		k := key{relType: relType, id: id}
		if _, exists := seen[k]; exists {
			return
		}
		seen[k] = struct{}{}
		*dst = append(*dst, RelationNeighbor{
			ID:           id,
			Title:        title,
			RelationType: relType,
		})
	}

	var supersededBy, supersedes, conflictsWith, related []RelationNeighbor

	for _, r := range rels.AsTarget {
		if r.JudgmentStatus != "judged" || r.SourceMissing || r.SourceIntID <= 0 {
			continue
		}
		switch r.Relation {
		case RelationSupersedes:
			add(&supersededBy, r.SourceIntID, r.SourceTitle, "superseded_by")
		case RelationConflictsWith:
			add(&conflictsWith, r.SourceIntID, r.SourceTitle, RelationConflictsWith)
		case RelationRelated, RelationCompatible, RelationScoped:
			add(&related, r.SourceIntID, r.SourceTitle, r.Relation)
		}
	}
	for _, r := range rels.AsSource {
		if r.JudgmentStatus != "judged" || r.TargetMissing || r.TargetIntID <= 0 {
			continue
		}
		switch r.Relation {
		case RelationSupersedes:
			add(&supersedes, r.TargetIntID, r.TargetTitle, RelationSupersedes)
		case RelationConflictsWith:
			add(&conflictsWith, r.TargetIntID, r.TargetTitle, RelationConflictsWith)
		case RelationRelated, RelationCompatible, RelationScoped:
			add(&related, r.TargetIntID, r.TargetTitle, r.Relation)
		}
	}

	if len(supersededBy) == 0 && len(supersedes) == 0 && len(conflictsWith) == 0 && len(related) == 0 {
		return nil
	}

	sortNeighbors := func(items []RelationNeighbor) {
		sort.Slice(items, func(i, j int) bool {
			if items[i].ID != items[j].ID {
				return items[i].ID < items[j].ID
			}
			return items[i].RelationType < items[j].RelationType
		})
	}
	sortNeighbors(supersededBy)
	sortNeighbors(supersedes)
	sortNeighbors(conflictsWith)
	sortNeighbors(related)

	out := &RelationsSummary{}
	remaining := maxTotal
	take := func(src []RelationNeighbor, dst *[]RelationNeighbor) {
		if len(src) == 0 {
			return
		}
		if remaining <= 0 {
			out.Truncated = true
			return
		}
		if len(src) > remaining {
			*dst = append(*dst, src[:remaining]...)
			remaining = 0
			out.Truncated = true
			return
		}
		*dst = append(*dst, src...)
		remaining -= len(src)
	}

	// Priority: SupersededBy -> ConflictsWith -> Supersedes -> RelatedIDs.
	take(supersededBy, &out.SupersededBy)
	take(conflictsWith, &out.ConflictsWith)
	take(supersedes, &out.Supersedes)
	take(related, &out.RelatedIDs)
	return out
}
