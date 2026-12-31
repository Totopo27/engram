package mcp

import (
	"errors"
	"strings"
	"testing"
)

func BenchmarkClassifyStoreError(b *testing.B) {
	cases := []struct {
		name string
		err  error
	}{
		{"unavailable", errors.New("sql: database is closed")},
		{"busy", errors.New("SQLITE_BUSY: database is locked")},
		{"domain_validation", errors.New("invalid query parameter")},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				classifyStoreError(tc.err)
			}
		})
	}
}

func BenchmarkSanitizeErrorMessage(b *testing.B) {
	cases := []struct {
		name string
		msg  string
	}{
		{"clean_short", "observation not found"},
		{"with_path_and_secret", `open C:\Users\alice\engram.db failed with Bearer abc.def.ghi token=tok123`},
		{"long_utf8", strings.Repeat("áéíóú🚀", 80)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sanitizeErrorMessage(tc.msg)
			}
		})
	}
}
