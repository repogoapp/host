package main

import (
	"testing"

	"github.com/repogoapp/host/internal/ids"
)

func BenchmarkHostID(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		ids.New()
	}
}
