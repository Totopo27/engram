package autosync

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/constants"
	"github.com/Gentleman-Programming/engram/v3/internal/secrets"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

type failingScanner struct{ err error }

func (f failingScanner) Scan(context.Context, string) ([]secrets.Finding, error) {
	return nil, f.err
}

func TestAutosync_SecretEgressGate(t *testing.T) {
	secret := "AKIA" + "9X8Y7Z6W5V4U3T2S"

	t.Run("holds_dirty_pushes_clean_and_continues_pull", func(t *testing.T) {
		ls := newFakeLocalStore()
		ls.mutations = []store.SyncMutation{
			{Seq: 1, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-clean", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-clean","project":"proj-a","content":"safe note"}`},
			{Seq: 2, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-dirty", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-dirty","project":"proj-a","content":"key=` + secret + `"}`},
		}
		tr := &fakeCloudTransport{
			pushResult: &PushMutationsResult{AcceptedSeqs: []int64{1}},
			pullResult: &PullMutationsResponse{},
		}
		mgr := New(ls, tr, DefaultConfig())
		mgr.cycle(context.Background())

		if len(tr.pushed) != 1 || len(tr.pushed[0]) != 1 || tr.pushed[0][0].EntityKey != "obs-clean" {
			t.Fatalf("expected only clean mutation to be pushed, got %+v", tr.pushed)
		}
		if len(ls.ackedSeqs) != 1 || ls.ackedSeqs[0] != 1 {
			t.Fatalf("expected only seq 1 acked, got %v", ls.ackedSeqs)
		}
		if tr.pullCalls != 1 {
			t.Fatalf("expected inbound pull to continue, pullCalls=%d", tr.pullCalls)
		}
		if ls.blockedReason != constants.ReasonSecretEgressBlocked {
			t.Fatalf("blockedReason = %q, want %q", ls.blockedReason, constants.ReasonSecretEgressBlocked)
		}
		if strings.Contains(ls.blockedMessage, secret) {
			t.Fatalf("blockedMessage leaked raw secret: %q", ls.blockedMessage)
		}
	})

	t.Run("scanner_error_fails_closed_without_pushing", func(t *testing.T) {
		ls := newFakeLocalStore()
		ls.mutations = []store.SyncMutation{
			{Seq: 1, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-clean", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-clean","project":"proj-a","content":"safe note"}`},
		}
		tr := &fakeCloudTransport{
			pushResult: &PushMutationsResult{AcceptedSeqs: []int64{1}},
			pullResult: &PullMutationsResponse{},
		}
		cfg := DefaultConfig()
		cfg.SecretScanner = failingScanner{err: errors.New("scanner unavailable")}
		mgr := New(ls, tr, cfg)
		mgr.cycle(context.Background())

		if len(tr.pushed) != 0 || tr.pushCalls != 0 {
			t.Fatalf("expected zero pushes on scanner failure, pushed=%+v pushCalls=%d", tr.pushed, tr.pushCalls)
		}
		if ls.failureMessage == "" {
			t.Fatal("expected failure recorded for backoff on scanner error")
		}
		if ls.blockedReason == constants.ReasonSecretEgressBlocked {
			t.Fatalf("scanner error must not be treated as safeOutboundBlock")
		}
	})

	t.Run("dirty_session_cascades_to_obs_and_relation_and_scans_delete_op", func(t *testing.T) {
		ls := newFakeLocalStore()
		ls.mutations = []store.SyncMutation{
			{Seq: 1, Project: "proj-a", Entity: store.SyncEntitySession, EntityKey: "s-dirty", Op: store.SyncOpUpsert, Payload: `{"id":"s-dirty","project":"proj-a","summary":"key=` + secret + `"}`},
			{Seq: 2, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-child", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-child","session_id":"s-dirty","project":"proj-a","content":"clean child"}`},
			{Seq: 3, Project: "proj-a", Entity: store.SyncEntityRelation, EntityKey: "rel-child", Op: store.SyncOpUpsert, Payload: `{"sync_id":"rel-child","source_id":" obs-child ","target_id":"obs-clean","project":"proj-a"}`},
			{Seq: 4, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-del-dirty", Op: store.SyncOpDelete, Payload: `{"sync_id":"obs-del-dirty","project":"proj-a","content":"key=` + secret + `"}`},
			{Seq: 5, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-clean", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-clean","session_id":"s-clean","project":"proj-a","content":"safe note"}`},
		}
		tr := &fakeCloudTransport{
			pushResult: &PushMutationsResult{AcceptedSeqs: []int64{5}},
			pullResult: &PullMutationsResponse{},
		}
		mgr := New(ls, tr, DefaultConfig())
		mgr.cycle(context.Background())

		if len(tr.pushed) != 1 || len(tr.pushed[0]) != 1 || tr.pushed[0][0].EntityKey != "obs-clean" {
			t.Fatalf("expected only obs-clean pushed, got %+v", tr.pushed)
		}
		if len(ls.ackedSeqs) != 1 || ls.ackedSeqs[0] != 5 {
			t.Fatalf("expected only seq 5 acked, got %v", ls.ackedSeqs)
		}
		if ls.blockedReason != constants.ReasonSecretEgressBlocked {
			t.Fatalf("blockedReason = %q, want %q", ls.blockedReason, constants.ReasonSecretEgressBlocked)
		}
	})

	t.Run("cross_project_shared_session_blank_key_cascades_before_push", func(t *testing.T) {
		ls := newFakeLocalStore()
		ls.mutations = []store.SyncMutation{
			{Seq: 1, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-dep-a", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-dep-a","session_id":"s-shared-dirty","project":"proj-a","content":"clean child"}`},
			{Seq: 2, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "obs-ok-a", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-ok-a","session_id":"s-clean","project":"proj-a","content":"safe note"}`},
			{Seq: 3, Project: "proj-b", Entity: store.SyncEntitySession, EntityKey: "", Op: store.SyncOpUpsert, Payload: `{"id":"s-shared-dirty","project":"proj-b","summary":"key=` + secret + `"}`},
		}
		tr := &fakeCloudTransport{
			pushResult: &PushMutationsResult{AcceptedSeqs: []int64{2}},
			pullResult: &PullMutationsResponse{},
		}
		mgr := New(ls, tr, DefaultConfig())
		mgr.cycle(context.Background())

		if len(tr.pushed) != 1 || len(tr.pushed[0]) != 1 || tr.pushed[0][0].EntityKey != "obs-ok-a" {
			t.Fatalf("expected only obs-ok-a pushed across groups, got %+v", tr.pushed)
		}
		if len(ls.ackedSeqs) != 1 || ls.ackedSeqs[0] != 2 {
			t.Fatalf("expected only seq 2 acked, got %v", ls.ackedSeqs)
		}
		if ls.blockedReason != constants.ReasonSecretEgressBlocked {
			t.Fatalf("blockedReason = %q, want %q", ls.blockedReason, constants.ReasonSecretEgressBlocked)
		}
	})
}
