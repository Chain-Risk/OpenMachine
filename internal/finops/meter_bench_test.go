package finops

import (
	"testing"
	"time"
)

func BenchmarkUsageAccumulate(b *testing.B) {
	p := DefaultPricing()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	u := UsageStats{LastTransitionAt: now}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		now = now.Add(time.Minute)
		state := "hibernated"
		if i%5 == 0 {
			state = "running"
		}
		u.Accumulate(state, now, 4, 4096, p)
	}
}

func BenchmarkAdvise(b *testing.B) {
	p := DefaultPricing()
	u := UsageStats{
		SampleCount:   50,
		PeakCPULoad1m: 0.18,
		AvgCPULoad1m:  0.07,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = Advise("demo", 4, 4096, u, p)
	}
}
