package finops

import (
	"fmt"
	"math"
	"time"
)

// Pricing holds hourly compute rates used to estimate cloud savings from hibernation and archival.
type Pricing struct {
	VCPUPerHour float64 `json:"vcpu_per_hour"`
	GiBPerHour  float64 `json:"gib_per_hour"`
}

// DefaultPricing approximates typical cloud on-demand VM pricing (~$0.035/vCPU-hr + $0.004/GiB-hr).
func DefaultPricing() Pricing {
	return Pricing{
		VCPUPerHour: 0.035,
		GiBPerHour:  0.004,
	}
}

// UsageStats tracks cumulative runtime and hibernation durations plus telemetry peaks for right-sizing.
type UsageStats struct {
	RunningSeconds     float64   `json:"running_seconds"`
	HibernatedSeconds  float64   `json:"hibernated_seconds"`
	ArchivedSeconds    float64   `json:"archived_seconds"`
	SampleCount        int       `json:"sample_count"`
	PeakCPULoad1m      float64   `json:"peak_cpu_load_1m"`
	AvgCPULoad1m       float64   `json:"avg_cpu_load_1m"`
	LastTransitionAt   time.Time `json:"last_transition_at,omitempty"`
	EstimatedSavedUSD  float64   `json:"estimated_saved_usd"`
	EstimatedBilledUSD float64   `json:"estimated_billed_usd"`
	HibernatedPct      float64   `json:"hibernated_pct"`
}

// Recommendation suggests right-sizing adjustments based on observed load telemetry.
type Recommendation struct {
	WorkspaceID        string  `json:"workspace_id"`
	CurrentVCPU        int     `json:"current_vcpu"`
	RecommendedVCPU    int     `json:"recommended_vcpu"`
	CurrentMemMiB      int     `json:"current_mem_mib"`
	RecommendedMemMiB  int     `json:"recommended_mem_mib"`
	MonthlySavingsHint float64 `json:"monthly_savings_hint_usd"`
	Reason             string  `json:"reason"`
}

// Summary aggregates FinOps metrics across all workspaces.
type Summary struct {
	Pricing             Pricing          `json:"pricing"`
	WorkspaceCount      int              `json:"workspace_count"`
	RunningCount        int              `json:"running_count"`
	HibernatedCount     int              `json:"hibernated_count"`
	ArchivedCount       int              `json:"archived_count"`
	TotalRunningHours   float64          `json:"total_running_hours"`
	TotalSavedHours     float64          `json:"total_saved_hours"`
	TotalBilledUSD      float64          `json:"total_billed_usd"`
	TotalSavedUSD       float64          `json:"total_saved_usd"`
	OverallHibernatePct float64          `json:"overall_hibernated_pct"`
	Recommendations     []Recommendation `json:"recommendations,omitempty"`
}

// HourlyRate returns the active compute cost per hour for a given vCPU count and RAM size.
func (p Pricing) HourlyRate(vcpu, memMiB int) float64 {
	if vcpu < 1 {
		vcpu = 1
	}
	if memMiB < 256 {
		memMiB = 256
	}
	gib := float64(memMiB) / 1024.0
	return float64(vcpu)*p.VCPUPerHour + gib*p.GiBPerHour
}

// Accumulate adds elapsed time since LastTransitionAt to the appropriate bucket and refreshes dollar totals.
func (u *UsageStats) Accumulate(state string, now time.Time, vcpu, memMiB int, pricing Pricing) {
	if !u.LastTransitionAt.IsZero() && now.After(u.LastTransitionAt) {
		delta := now.Sub(u.LastTransitionAt).Seconds()
		switch state {
		case "running":
			u.RunningSeconds += delta
		case "hibernated":
			u.HibernatedSeconds += delta
		case "archived":
			u.ArchivedSeconds += delta
		}
	}
	u.LastTransitionAt = now
	u.Recompute(vcpu, memMiB, pricing)
}

// RecordCPU updates rolling average and peak CPU load samples for right-sizing advice.
func (u *UsageStats) RecordCPU(load1m float64) {
	if load1m < 0 {
		return
	}
	u.AvgCPULoad1m = (u.AvgCPULoad1m*float64(u.SampleCount) + load1m) / float64(u.SampleCount+1)
	u.SampleCount++
	if load1m > u.PeakCPULoad1m {
		u.PeakCPULoad1m = load1m
	}
}

// Recompute updates derived percentages and USD estimates.
func (u *UsageStats) Recompute(vcpu, memMiB int, pricing Pricing) {
	ratePerSec := pricing.HourlyRate(vcpu, memMiB) / 3600.0
	savedSecs := u.HibernatedSeconds + u.ArchivedSeconds
	totalSecs := u.RunningSeconds + savedSecs
	u.EstimatedBilledUSD = round4(u.RunningSeconds * ratePerSec)
	u.EstimatedSavedUSD = round4(savedSecs * ratePerSec)
	if totalSecs > 0 {
		u.HibernatedPct = round2((savedSecs / totalSecs) * 100.0)
	}
}

// Advise returns a right-sizing suggestion if sufficient samples indicate over-provisioning.
func Advise(workspaceID string, vcpu, memMiB int, u UsageStats, pricing Pricing) *Recommendation {
	if u.SampleCount < 5 {
		return nil
	}
	recVCPU := vcpu
	recMem := memMiB
	var reasons []string

	if vcpu > 1 && u.PeakCPULoad1m < 0.35 && u.AvgCPULoad1m < 0.15 {
		recVCPU = max(1, vcpu/2)
		reasons = append(reasons, fmt.Sprintf("peak CPU load %.2f < 0.35", u.PeakCPULoad1m))
	}
	if memMiB > 512 && u.AvgCPULoad1m < 0.20 {
		recMem = max(512, memMiB/2)
		reasons = append(reasons, fmt.Sprintf("avg load %.2f supports halving RAM", u.AvgCPULoad1m))
	}
	if recVCPU == vcpu && recMem == memMiB {
		return nil
	}
	diffPerHr := pricing.HourlyRate(vcpu, memMiB) - pricing.HourlyRate(recVCPU, recMem)
	reason := reasons[0]
	if len(reasons) > 1 {
		reason = reasons[0] + "; " + reasons[1]
	}
	return &Recommendation{
		WorkspaceID:        workspaceID,
		CurrentVCPU:        vcpu,
		RecommendedVCPU:    recVCPU,
		CurrentMemMiB:      memMiB,
		RecommendedMemMiB:  recMem,
		MonthlySavingsHint: round2(diffPerHr * 730.0),
		Reason:             reason,
	}
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
