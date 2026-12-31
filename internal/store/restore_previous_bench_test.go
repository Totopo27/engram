package store

import (
	"fmt"
	"testing"
)

func seedRestoreBench(b *testing.B, enrolled bool, nSources int) (*Store, []int64, int64, string) {
	b.Helper()
	s, err := New(Config{
		DataDir:              b.TempDir(),
		MaxObservationLength: 50000,
		MaxContextResults:    20,
		MaxSearchResults:     20,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	if err := s.CreateSession("bench-r", "bench-rp", ""); err != nil {
		b.Fatal(err)
	}
	if enrolled {
		if err := s.EnrollProject("bench-rp"); err != nil {
			b.Fatal(err)
		}
	}
	ids := make([]int64, 0, nSources)
	for i := 0; i < nSources; i++ {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "bench-r",
			Project:   "bench-rp",
			Scope:     "project",
			Type:      "decision",
			Title:     fmt.Sprintf("Source %d", i),
			Content:   fmt.Sprintf("Detailed source rationale %d for rollback benchmark.", i),
		})
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	survID, fp := reconsolidateBench(b, s, ids)
	return s, ids, survID, fp
}

func reconsolidateBench(b *testing.B, s *Store, ids []int64) (int64, string) {
	b.Helper()
	cp, err := s.ConsolidateObservations(ConsolidateParams{IDs: ids})
	if err != nil {
		b.Fatal(err)
	}
	cr, err := s.ConsolidateObservations(ConsolidateParams{IDs: ids, Confirm: true, Fingerprint: cp.Plan.Fingerprint})
	if err != nil {
		b.Fatal(err)
	}
	rp, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: cr.Survivor.ID})
	if err != nil {
		b.Fatal(err)
	}
	return cr.Survivor.ID, rp.Plan.Fingerprint
}

func BenchmarkRestorePrevious_Preview(b *testing.B) {
	for _, n := range []int{2, 5} {
		b.Run(fmt.Sprintf("sources_%d", n), func(b *testing.B) {
			s, _, survID, _ := seedRestoreBench(b, true, n)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survID}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRestorePrevious_Confirm(b *testing.B) {
	cases := []struct {
		name     string
		enrolled bool
		nSources int
	}{
		{"unenrolled_2", false, 2},
		{"enrolled_2", true, 2},
		{"enrolled_5", true, 5},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			s, ids, survID, fp := seedRestoreBench(b, tc.enrolled, tc.nSources)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.RestorePrevious(RestorePreviousParams{
					SurvivorID:  survID,
					Confirm:     true,
					Fingerprint: fp,
				}); err != nil {
					b.Fatal(err)
				}
				if i+1 < b.N {
					b.StopTimer()
					survID, fp = reconsolidateBench(b, s, ids)
					b.StartTimer()
				}
			}
		})
	}
}
