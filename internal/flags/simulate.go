package flags

import "fmt"

// InferenceFloorPerVariant mirrors Flagsmith Experimentation's data floor: the
// Bayesian engine reports no win probability below roughly 50 exposed
// identities per variant (plus a minimum conversion count per arm).
const InferenceFloorPerVariant = 50

// SRMAlarmPValue is the sample-ratio-mismatch alarm level from Flagsmith's own
// experimentation stats; below it the assignment is untrustworthy and a ship
// must not happen regardless of win probability.
const SRMAlarmPValue = 0.001

// SimulateInputs expands a small labelled cohort into n deterministic
// simulated identities. The hackathon rules explicitly allow simulated
// traffic; every simulated row is marked Simulated so the UI, the events and
// the demo all label it as simulation rather than live traffic. Identities
// are stable (sim-%06d) so replays are reproducible and re-running a cohort
// refreshes results instead of duplicating conversions.
func SimulateInputs(base []ReplayInput, n int) []ReplayInput {
	if len(base) == 0 || n <= 0 {
		return nil
	}
	out := make([]ReplayInput, 0, n)
	for i := 0; i < n; i++ {
		sim := base[i%len(base)]
		sim.DecisionID = -int64(1_000_000 + i) // negative ids can never collide with real decisions
		sim.Identifier = fmt.Sprintf("sim-%06d", i)
		sim.Simulated = true
		out = append(out, sim)
	}
	return out
}

// FloorMet reports whether the replayed cohort has crossed Flagsmith's
// per-variant inference floor on either the local replay counts (always
// available) or the warehouse exposure counts (when results are back).
func (r *Rollout) FloorMet() bool {
	control, candidate := r.Summary.Total[Control], r.Summary.Total[Candidate]
	if r.Results != nil {
		for _, m := range r.Results.Metrics {
			if v, ok := m.Variants[Control]; ok && v.N > control {
				control = v.N
			}
			if v, ok := m.Variants[Candidate]; ok && v.N > candidate {
				candidate = v.N
			}
		}
	}
	return control >= InferenceFloorPerVariant && candidate >= InferenceFloorPerVariant
}

// WinAssessment applies Flagsmith's own verdict rules (chance to win ≥
// threshold, ≥50 identities per arm, SRM not alarming) plus sekats' guardrail
// (the candidate must not introduce more policy violations than control).
// It never fabricates a win: every gate must pass on measured data.
func (r *Rollout) WinAssessment(thresholdPct float64) (bool, string) {
	if !r.FloorMet() {
		return false, fmt.Sprintf("below inference floor (control %d, candidate %d enrolled; need %d per variant)",
			r.Summary.Total[Control], r.Summary.Total[Candidate], InferenceFloorPerVariant)
	}
	if !r.CandidateWinOK {
		return false, "warehouse inference not available yet (refresh pending or conversions still collecting)"
	}
	if r.CandidateWinOK && r.Results != nil && r.Results.SRMPresent && r.Results.SRMPValue < SRMAlarmPValue {
		return false, fmt.Sprintf("sample-ratio mismatch alarm (SRM p=%.4f < %.3f); refusing to ship on untrustworthy assignment", r.Results.SRMPValue, SRMAlarmPValue)
	}
	if r.CandidateWinPct < thresholdPct {
		return false, fmt.Sprintf("candidate win probability %.1f%% below %.0f%% ship threshold", r.CandidateWinPct, thresholdPct)
	}
	cv, cc := r.Summary.Violations[Candidate], r.Summary.Violations[Control]
	if cv > cc {
		return false, fmt.Sprintf("guardrail violated: candidate policy violations %d > control %d", cv, cc)
	}
	return true, fmt.Sprintf("candidate win probability %.1f%% ≥ %.0f%% · floor met (control %d / candidate %d) · SRM ok · guardrail clean (violations candidate %d ≤ control %d)",
		r.CandidateWinPct, thresholdPct, r.Summary.Total[Control], r.Summary.Total[Candidate], cv, cc)
}
