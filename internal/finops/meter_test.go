package finops

import (
	"testing"
	"time"
)

func TestUsageAccumulateAndRightSizingAdvice(t *testing.T) {
	p := DefaultPricing()
	base := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	u := UsageStats{LastTransitionAt: base}

	// 1 hour running + 9 hours hibernated = 90% hibernated.
	u.Accumulate("running", base.Add(1*time.Hour), 4, 4096, p)
	u.Accumulate("hibernated", base.Add(10*time.Hour), 4, 4096, p)

	if u.HibernatedPct != 90 {
		t.Fatalf("HibernatedPct = %.2f, want 90", u.HibernatedPct)
	}
	if u.EstimatedSavedUSD <= u.EstimatedBilledUSD {
		t.Fatalf("expected saved (%.4f) > billed (%.4f)", u.EstimatedSavedUSD, u.EstimatedBilledUSD)
	}

	for range 6 {
		u.RecordCPU(0.05)
	}
	rec := Advise("api", 4, 4096, u, p)
	if rec == nil || rec.RecommendedVCPU != 2 || rec.RecommendedMemMiB != 2048 || rec.MonthlySavingsHint <= 0 {
		t.Fatalf("unexpected recommendation: %+v", rec)
	}
}
