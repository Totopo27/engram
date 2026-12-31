package store

import (
	"fmt"
	"sync/atomic"
	"testing"
)

func seedLocalAccessBench(b *testing.B, n int) (*Store, []int64) {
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
	if err := s.CreateSession("la-bench", "la-proj", ""); err != nil {
		b.Fatal(err)
	}
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "la-bench",
			Project:   "la-proj",
			Type:      "decision",
			Title:     fmt.Sprintf("Bench Obs %d", i),
			Content:   fmt.Sprintf("Local access benchmark payload %d", i),
		})
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	return s, ids
}

func BenchmarkGetObservation_Baseline(b *testing.B) {
	s, ids := seedLocalAccessBench(b, 50)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.GetObservation(ids[i%len(ids)]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGetObservation_WithLocalAccess(b *testing.B) {
	s, ids := seedLocalAccessBench(b, 50)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := ids[i%len(ids)]
		if _, err := s.GetObservation(id); err != nil {
			b.Fatal(err)
		}
		if err := s.RecordObservationAccess(id); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGetObservationLocalAccess_Batch10(b *testing.B) {
	s, ids := seedLocalAccessBench(b, 10)
	for _, id := range ids {
		for k := 0; k < 3; k++ {
			if err := s.RecordObservationAccess(id); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.GetObservationLocalAccess(ids); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLocalAccess_ConcurrentReadWrite(b *testing.B) {
	s, ids := seedLocalAccessBench(b, 100)
	var seq atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := seq.Add(1)
			id := ids[int(n)%len(ids)]
			switch n % 5 {
			case 0:
				c := fmt.Sprintf("updated payload %d", n)
				if _, err := s.UpdateObservation(id, UpdateObservationParams{Content: &c}); err != nil {
					b.Fatal(err)
				}
			default:
				if _, err := s.GetObservation(id); err != nil {
					b.Fatal(err)
				}
				if err := s.RecordObservationAccess(id); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}
