package flags

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sneldao/sekats/internal/engine"
)

// ReplayInput is the adapter-neutral evidence needed to shadow one historical
// decision under the original or candidate action. CorrectAction is the
// human-adjudicated action; empty means the row is unlabelled and must not be
// counted as a conversion either way. Identifier overrides the default
// decision-<id> identity (used for simulated cohort members); Simulated marks
// rows that are labelled simulation, never live traffic.
type ReplayInput struct {
	DecisionID      int64
	Identifier      string
	Simulated       bool
	Phase           string
	ContextCode     string
	Pot             float64
	OriginalAction  string
	CandidateAction string
	CorrectAction   string
}

func identifierOf(in ReplayInput) string {
	if in.Identifier != "" {
		return in.Identifier
	}
	return identityFor(in.DecisionID)
}

// RunReplay evaluates stable decision identities in Flagsmith, applies only
// the assigned variant's action to immutable history, and sends exposures plus
// human-verdict alignment and violation events. A failed or unenrolled remote evaluation never fabricates
// candidate behaviour: it falls back to control and records why.
func (c *Client) RunReplay(ctx context.Context, r Rollout, inputs []ReplayInput, policy *engine.PolicyDoc, rules []engine.Rule) (ReplaySummary, []ReplayRow, error) {
	return c.RunReplayEx(ctx, r, inputs, policy, rules, nil)
}

// RunReplayEx is RunReplay with cohort-extension dedup: identities in
// sentBefore are still evaluated and counted in the summary rows, but their
// events are not re-sent, so extending a cohort never double-counts
// conversions in the warehouse. Pass only identities confirmed sent in a
// previously successful batch.
func (c *Client) RunReplayEx(ctx context.Context, r Rollout, inputs []ReplayInput, policy *engine.PolicyDoc, rules []engine.Rule, sentBefore map[int64]bool) (ReplaySummary, []ReplayRow, error) {
	summary := emptySummary()
	rows := make([]ReplayRow, len(inputs))
	events := make([]Event, 0, len(inputs)*3)
	now := time.Now().UnixMilli()
	exposures := 0

	// Evaluate identities concurrently (a simulated cohort can be hundreds of
	// edge calls) but build rows in input order so replays stay deterministic.
	evals := make([]Evaluation, len(inputs))
	errs := make([]error, len(inputs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range inputs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			evals[i], errs[i] = c.Evaluate(ctx, r.FlagName, identifierOf(inputs[i]))
		}(i)
	}
	wg.Wait()

	for i, input := range inputs {
		identifier := identifierOf(input)
		evaluation, err := evals[i], errs[i]
		row := ReplayRow{
			DecisionID: input.DecisionID,
			Identifier: identifier,
			Variant:    Control,
			Source:     "remote",
		}
		if input.Simulated {
			row.Source = "simulated"
		}
		if err != nil {
			row.Source = "control_fallback"
			if input.Simulated {
				row.Source = "simulated_control_fallback"
			}
			row.Error = err.Error()
			summary.Errors++
		} else {
			row.Variant = evaluation.Variant
			row.Enrolled = evaluation.InExperiment && evaluation.Enabled
			row.ExperimentID = evaluation.ExperimentID
			switch {
			case !evaluation.Enabled:
				row.Source = "flag_disabled"
				row.Variant = Control
			case !evaluation.InExperiment:
				row.Source = "unenrolled"
				row.Variant = Control
			}
		}

		action := input.OriginalAction
		if row.Enrolled && row.Variant == Candidate {
			action = input.CandidateAction
		}
		row.ShadowAction = action
		row.Agree = input.CorrectAction != "" && strings.EqualFold(strings.TrimSpace(action), strings.TrimSpace(input.CorrectAction))
		decision := engine.Decision{
			ID: input.DecisionID, Phase: input.Phase, ContextCode: input.ContextCode,
			Action: action, Pot: input.Pot,
		}
		report := engine.RunRules(rules, policy, []engine.Decision{decision})
		row.Violations = len(report.Violations)
		rows[i] = row
		summary.Replayed++

		if !row.Enrolled {
			continue
		}
		variant := row.Variant
		if variant != Candidate {
			variant = Control
			row.Variant = Control
		}
		summary.Enrolled++
		summary.Total[variant]++
		if row.Agree {
			summary.Agree[variant]++
		}
		summary.Violations[variant] += row.Violations

		if sentBefore[input.DecisionID] {
			continue
		}
		source := "shadow_replay"
		if input.Simulated {
			source = "simulated_replay"
		}
		metadata := map[string]any{
			"experiment_id": r.ExperimentID, "draft_id": r.DraftID,
			"decision_id": input.DecisionID, "source": source,
		}
		traits := map[string]any{"phase": input.Phase, "context": input.ContextCode}
		events = append(events, Event{
			Event: "$flag_exposure", FeatureName: r.FlagName, Identifier: identifier,
			Value: variant, Traits: traits, Metadata: metadata, Timestamp: now,
		})
		exposures++
		if input.CorrectAction != "" {
			alignment := "0"
			if row.Agree {
				alignment = "1"
			}
			events = append(events, Event{
				Event: AgreementEvent, FeatureName: r.FlagName, Identifier: identifier,
				Value: alignment, Traits: traits, Metadata: metadata, Timestamp: now,
			})
		}
		if row.Violations > 0 {
			events = append(events, Event{
				Event: ViolationEvent, FeatureName: r.FlagName, Identifier: identifier,
				Value: strconv.Itoa(row.Violations), Traits: traits, Metadata: metadata, Timestamp: now,
			})
		}
	}

	sendErr := c.SendEvents(ctx, events)
	if sendErr == nil {
		summary.ExposureSent = exposures
	}
	summary.LastReplayAt = time.Now().UTC()
	if sendErr != nil {
		return summary, rows, fmt.Errorf("send experiment events: %w", sendErr)
	}
	return summary, rows, nil
}
