// Command flagctl is sekats' standalone Flagsmith experiment operator: the
// same provision → replay → poll → propose → (human) ship loop the console
// runs, packaged as a CLI so any team can drive a Flagsmith experiment on
// their own labelled decision log without the poker fixtures.
//
//	flagctl run  --draft-id my-change --rule "prefer check here" \
//	             --decisions decisions.jsonl --sim 600 --poll 12
//	flagctl ship --draft-id my-change        # the human approval gate
//	flagctl status --draft-id my-change
//
// decisions.jsonl rows: {"decision_id":26175,"phase":"flop","context_code":"A7o",
// "pot":9,"original_action":"bet","candidate_action":"check","correct_action":"check"}
//
// Credentials come from the environment or an env file (--env, default
// data/state/flagsmith.env when present): FLAGSMITH_API_TOKEN,
// FLAGSMITH_PROJECT_ID, FLAGSMITH_ENVIRONMENT_KEY, FLAGSMITH_SERVER_ENVIRONMENT_KEY.
// The run command never ships anything; ship is a separate explicit command,
// which is the human approval.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sneldao/sekats/internal/engine"
	"github.com/sneldao/sekats/internal/flags"
)

type decisionRow struct {
	DecisionID      int64   `json:"decision_id"`
	Phase           string  `json:"phase"`
	ContextCode     string  `json:"context_code"`
	Pot             float64 `json:"pot"`
	OriginalAction  string  `json:"original_action"`
	CandidateAction string  `json:"candidate_action"`
	CorrectAction   string  `json:"correct_action"`
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "usage: flagctl <run|ship|status> [flags]\n")
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	draftID := fs.String("draft-id", "", "draft id (becomes the flag name sekats_policy_<id>)")
	rule := fs.String("rule", "", "drafted policy line (goes into the experiment hypothesis)")
	decisionsPath := fs.String("decisions", "", "labelled decisions JSONL (run only)")
	sim := fs.Int("sim", 0, "simulated cohort size (labelled simulation; 0 = off)")
	state := fs.String("state", "flagsmith_rollouts.json", "rollout state file (shared with the console when pointed at data/state/flagsmith_rollouts.json)")
	envFile := fs.String("env", defaultEnvFile(), "env file with Flagsmith credentials")
	policies := fs.String("policy", "", "optional policy doc JSON for violation rules")
	rulesPath := fs.String("rules", "", "optional declarative rules JSON for violation guardrail")
	poll := fs.Int("poll", 6, "result refresh polls before giving up")
	pollEvery := fs.Duration("poll-every", 10*time.Second, "delay between result polls")
	fs.Parse(os.Args[2:])

	if *draftID == "" {
		log.Fatal("--draft-id is required")
	}
	loadEnvFile(*envFile)
	cfg := flags.ConfigFromEnv()
	if *sim > 0 {
		cfg.SimIdentities = *sim
	}
	client := flags.NewClient(cfg)
	if !cfg.Configured() {
		log.Fatal("Flagsmith is not configured: set FLAGSMITH_API_TOKEN, FLAGSMITH_PROJECT_ID, FLAGSMITH_ENVIRONMENT_KEY, FLAGSMITH_SERVER_ENVIRONMENT_KEY (or pass --env)")
	}
	store := flags.NewStore(*state)
	if err := store.Load(); err != nil {
		log.Fatalf("load state: %v", err)
	}
	ctx := context.Background()

	switch cmd {
	case "run":
		if *decisionsPath == "" {
			log.Fatal("run requires --decisions")
		}
		if err := run(ctx, client, store, *state, *draftID, *rule, *decisionsPath, *sim, *policies, *rulesPath, *poll, *pollEvery); err != nil {
			log.Fatal(err)
		}
	case "ship":
		if err := ship(ctx, client, store, *draftID, *poll, *pollEvery); err != nil {
			log.Fatal(err)
		}
	case "retire":
		if err := retire(ctx, client, store, *draftID); err != nil {
			log.Fatal(err)
		}
	case "status":
		r, ok := store.Get(*draftID)
		if !ok {
			log.Fatalf("no rollout state for %s in %s", *draftID, *state)
		}
		refresh(ctx, client, &r)
		_ = store.Put(r)
		printRollout(os.Stdout, r, cfg.WinThresholdPct)
	default:
		log.Fatalf("unknown command %q", cmd)
	}
}

func run(ctx context.Context, client *flags.Client, store *flags.Store, statePath, draftID, rule, decisionsPath string, sim int, policyPath, rulesPath string, poll int, pollEvery time.Duration) error {
	inputs, err := loadDecisions(decisionsPath)
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		return fmt.Errorf("no labelled rows in %s", decisionsPath)
	}
	draft := engine.Draft{ID: draftID, Rule: rule, Status: engine.DraftApproved}
	prov, err := client.ProvisionExperiment(ctx, draft)
	if err != nil {
		return fmt.Errorf("provision: %w", err)
	}
	r, ok := store.Get(draftID)
	if !ok {
		r = flags.Rollout{DraftID: draftID, FlagName: flags.FlagName(draftID)}
	}
	if r.ExperimentID != 0 && r.ExperimentID != prov.Experiment.ID {
		// A versioned successor experiment (the predecessor completed and is
		// immutable history) starts a fresh measurement era: prior rows and
		// counts belong to the old experiment and must not dedup or inflate
		// the new one.
		log.Printf("experiment %d superseded by %d — resetting local measurement state", r.ExperimentID, prov.Experiment.ID)
		r.Rows = nil
		r.Summary = flags.ReplaySummary{}
	}
	r.Status = flags.StatusRunning
	r.FeatureID, r.VariantID, r.ExperimentID = prov.Feature.ID, prov.Variant.ID, prov.Experiment.ID
	r.AgreementMetricID, r.ViolationMetricID = prov.AgreementMetricID, prov.ViolationMetricID
	r.RolloutPercent, r.CandidatePercent = client.Config().RolloutPercent, client.Config().CandidatePercent
	r.DashboardURL = strings.TrimRight(client.Config().DashboardURL, "/") + fmt.Sprintf("/project/%d/environment/%s/experiments/%d", client.Config().ProjectID, client.Config().EnvironmentKey, prov.Experiment.ID)
	log.Printf("provisioned flag=%s feature=%d variant=%d experiment=%d (%s)", r.FlagName, r.FeatureID, r.VariantID, r.ExperimentID, r.DashboardURL)

	pol, rules, err := loadPolicyRules(policyPath, rulesPath)
	if err != nil {
		return err
	}
	// Dedup: identities confirmed sent in a previous successful batch are
	// evaluated and counted locally but their events are not re-sent.
	sentBefore := map[int64]bool{}
	if r.Summary.ExposureSent > 0 {
		for _, row := range r.Rows {
			if row.Enrolled {
				sentBefore[row.DecisionID] = true
			}
		}
	}
	summary, rows, err := client.RunReplayEx(ctx, r, inputs, pol, rules, sentBefore)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	r.Summary.Merge(summary)
	r.Rows = append(r.Rows, rows...)
	log.Printf("replayed %d labelled rows: %d enrolled (%d control / %d candidate), %d exposures sent this batch", summary.Replayed, summary.Enrolled, summary.Total[flags.Control], summary.Total[flags.Candidate], summary.ExposureSent)

	if sim > 0 {
		simInputs := flags.SimulateInputs(inputs, sim)
		ssum, srows, err := client.RunReplayEx(ctx, r, simInputs, pol, rules, sentBefore)
		if err != nil {
			return fmt.Errorf("simulated replay: %w", err)
		}
		r.Rows = append(r.Rows, srows...)
		r.Summary.Merge(ssum)
		r.Simulated += len(simInputs)
		log.Printf("simulated cohort (labelled simulation): +%d identities, %d enrolled this batch (%d control / %d candidate)", len(simInputs), ssum.Enrolled, ssum.Total[flags.Control], ssum.Total[flags.Candidate])
	}

	refresh(ctx, client, &r)
	for i := 0; i < poll && !r.CandidateWinOK; i++ {
		log.Printf("warehouse inference not ready yet (poll %d/%d), sleeping %s", i+1, poll, pollEvery)
		time.Sleep(pollEvery)
		refresh(ctx, client, &r)
	}
	if err := store.Put(r); err != nil {
		return err
	}
	win, why := r.WinAssessment(client.Config().WinThresholdPct)
	printRollout(os.Stdout, r, client.Config().WinThresholdPct)
	fmt.Printf("\nverdict: win=%v\n%s\n", win, why)
	if win {
		fmt.Printf("human gate: run `flagctl ship --draft-id %s --state %s` to roll the candidate to 100%% on %s\n", draftID, statePath, r.FlagName)
	}
	return nil
}

func ship(ctx context.Context, client *flags.Client, store *flags.Store, draftID string, poll int, pollEvery time.Duration) error {
	r, ok := store.Get(draftID)
	if !ok {
		return fmt.Errorf("no rollout state for %s — run first", draftID)
	}
	if r.Status == flags.StatusShipped {
		return fmt.Errorf("already shipped at %s", r.ShippedAt.Format(time.RFC3339))
	}
	refresh(ctx, client, &r)
	for i := 0; i < poll && !r.CandidateWinOK; i++ {
		time.Sleep(pollEvery)
		refresh(ctx, client, &r)
	}
	win, why := r.WinAssessment(client.Config().WinThresholdPct)
	_ = store.Put(r)
	if !win {
		return fmt.Errorf("refusing to ship: %s", why)
	}
	// This explicit command is the human approval. The agent measured the
	// winner; only a person completes the rollout.
	completed, err := client.CompleteExperiment(ctx, r.ExperimentID, r.VariantID)
	if err != nil {
		return fmt.Errorf("complete experiment: %w", err)
	}
	r.Status = flags.StatusShipped
	r.ShippedAt = time.Now().UTC()
	r.Proposal = why
	if err := store.Put(r); err != nil {
		return err
	}
	status := "completed"
	if completed != nil && completed.Status != "" {
		status = completed.Status
	}
	fmt.Printf("shipped: experiment %d %s with rollout_decision=variant (%d) — candidate is now 100%% on %s\n%s\n", r.ExperimentID, status, r.VariantID, r.FlagName, why)
	return nil
}

func refresh(ctx context.Context, client *flags.Client, r *flags.Rollout) {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_ = client.RefreshResults(runCtx, r.ExperimentID)
	if results, err := client.Results(runCtx, r.ExperimentID); err == nil && results != nil {
		r.Results = results
		if chance, ok := results.CandidateChanceToWin(r.AgreementMetricID); ok {
			r.CandidateWinPct = chance * 100
			r.CandidateWinOK = true
		} else {
			r.CandidateWinPct = 0
			r.CandidateWinOK = false
		}
	}
}

func printRollout(w *os.File, r flags.Rollout, threshold float64) {
	fmt.Fprintf(w, "draft=%s flag=%s status=%s experiment=%d\n", r.DraftID, r.FlagName, r.Status, r.ExperimentID)
	fmt.Fprintf(w, "replay: %d rows (%d simulated), enrolled %d (control %d / candidate %d), exposures sent %d\n",
		r.Summary.Replayed, r.Simulated, r.Summary.Enrolled, r.Summary.Total[flags.Control], r.Summary.Total[flags.Candidate], r.Summary.ExposureSent)
	fmt.Fprintf(w, "alignment: control %d/%d, candidate %d/%d · violations: control %d, candidate %d\n",
		r.Summary.Agree[flags.Control], r.Summary.Total[flags.Control], r.Summary.Agree[flags.Candidate], r.Summary.Total[flags.Candidate],
		r.Summary.Violations[flags.Control], r.Summary.Violations[flags.Candidate])
	if r.CandidateWinOK {
		srm := "n/a"
		if r.Results != nil && r.Results.SRMPresent {
			srm = fmt.Sprintf("%.4f", r.Results.SRMPValue)
		}
		fmt.Fprintf(w, "flagsmith candidate win probability: %.1f%% (SRM p=%s, ship threshold %.0f%%)\n", r.CandidateWinPct, srm, threshold)
	} else {
		fmt.Fprintf(w, "flagsmith inference: not available (below data floor or warehouse refresh pending)\n")
	}
	if r.Proposal != "" {
		fmt.Fprintf(w, "proposal: %s\n", r.Proposal)
	}
	if r.DashboardURL != "" {
		fmt.Fprintf(w, "dashboard: %s\n", r.DashboardURL)
	}
}

func loadDecisions(path string) ([]flags.ReplayInput, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []flags.ReplayInput
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row decisionRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("bad JSONL row %q: %w", line, err)
		}
		out = append(out, flags.ReplayInput{
			DecisionID: row.DecisionID, Phase: row.Phase, ContextCode: row.ContextCode, Pot: row.Pot,
			OriginalAction: row.OriginalAction, CandidateAction: row.CandidateAction, CorrectAction: row.CorrectAction,
		})
	}
	return out, sc.Err()
}

func loadPolicyRules(policyPath, rulesPath string) (*engine.PolicyDoc, []engine.Rule, error) {
	pol := engine.NewPolicyDoc(1, nil, nil)
	if policyPath != "" {
		raw, err := os.ReadFile(policyPath)
		if err != nil {
			return nil, nil, err
		}
		var doc struct {
			Version int                 `json:"version"`
			Lists   map[string][]string `json:"lists"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, nil, fmt.Errorf("parse policy: %w", err)
		}
		pol = engine.NewPolicyDoc(doc.Version, raw, doc.Lists)
	}
	var rules []engine.Rule
	if rulesPath != "" {
		var err error
		rules, err = engine.LoadRules(rulesPath)
		if err != nil {
			return nil, nil, err
		}
	}
	return pol, rules, nil
}

func loadEnvFile(path string) {
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

func defaultEnvFile() string {
	if _, err := os.Stat(filepath.Join("data", "state", "flagsmith.env")); err == nil {
		return filepath.Join("data", "state", "flagsmith.env")
	}
	return ""
}

// retire is the human decision at the end of a lost experiment: complete with
// rollout_decision=control so the candidate is retired and control serves
// everyone on the same flag. It requires the measurement to actually be in —
// retiring blind is exactly the binary-approval mistake the loop replaces.
func retire(ctx context.Context, client *flags.Client, store *flags.Store, draftID string) error {
	r, ok := store.Get(draftID)
	if !ok {
		return fmt.Errorf("no rollout state for %s — run first", draftID)
	}
	refresh(ctx, client, &r)
	if !r.CandidateWinOK {
		return fmt.Errorf("warehouse inference not available yet — refusing to retire blind")
	}
	if r.CandidateWinPct >= client.Config().WinThresholdPct {
		return fmt.Errorf("candidate win probability %.1f%% meets the ship threshold — use ship, not retire", r.CandidateWinPct)
	}
	if _, err := client.CompleteExperimentDecision(ctx, r.ExperimentID, "control", r.VariantID); err != nil {
		return fmt.Errorf("complete experiment: %w", err)
	}
	r.Status = flags.StatusRetired
	r.RetiredAt = time.Now().UTC()
	r.Proposal = fmt.Sprintf("candidate retired: win probability %.1f%% below threshold — control rolls out to everyone", r.CandidateWinPct)
	if err := store.Put(r); err != nil {
		return err
	}
	fmt.Printf("retired: experiment %d completed with rollout_decision=control — candidate retired, control serves 100%% on %s\n", r.ExperimentID, r.FlagName)
	return nil
}
