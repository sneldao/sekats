// Command server runs the Sekats console: a server-rendered Go + htmx app
// that turns an autonomous agent's own policy and review data into a
// checkable quality surface. See docs/PLAN.md.
//
// Data source: by default the console serves the frozen fixture export in
// data/. When a synced snapshot of the agent's live SQLite log is present
// (data/live/arena-poker.sqlite3 by default, or the path in SEKATS_DB —
// produced by tools/sync_live.sh), it opens the snapshot read-only and
// refreshes whenever the file changes, so the screens reflect the current
// state of the log rather than a stale export. SEKATS_DB=off forces
// fixture mode.
//
// Adapter: SEKATS_ADAPTER selects the domain adapter (default "poker");
// it supplies the policy list lookups, the declarative rules, the pattern
// buckets, and the drafted policy edits.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sneldao/sekats/internal/adapters"
	"github.com/sneldao/sekats/internal/adapters/poker"
	"github.com/sneldao/sekats/internal/adapters/summarizer"
	"github.com/sneldao/sekats/internal/attest"
	"github.com/sneldao/sekats/internal/engine"
	"github.com/sneldao/sekats/internal/enrich"
	"github.com/sneldao/sekats/internal/flags"
	"github.com/sneldao/sekats/internal/jury"
	"github.com/sneldao/sekats/internal/live"
	"github.com/sneldao/sekats/internal/monad"
	"github.com/sneldao/sekats/internal/policy"
	"github.com/sneldao/sekats/internal/promotion"
	"github.com/sneldao/sekats/internal/quality"
	"github.com/sneldao/sekats/internal/review"
	"github.com/sneldao/sekats/internal/store"
	"github.com/sneldao/sekats/internal/trends"
	"github.com/sneldao/sekats/internal/verdicts"
)

type app struct {
	tmpl             *template.Template
	dataDir          string
	adapter          adapters.Adapter
	data             *dataSource
	vStore           *verdicts.Store
	promos           *promotion.Store
	rollouts         *flags.Store
	flagger          *flags.Client
	promoteThreshold int
	anchorer         attest.Anchorer // nil = on-chain anchoring disabled
	attests          *attest.Store
	attestExplorer   string // base URL for tx links, even when signing is off
	attestContract   string // read-only config, independent of signing
	juryContract     string // permissionless juror-verdict contract, "" = off
	publicRPC        string
	treasury         *monad.TreasuryReader
	enricher         *enrich.Client
	juryWatcher      *jury.Watcher
	approvalMu       sync.Mutex // serialize approval/discard/relay transitions
	agentMu          sync.Mutex // serializes the experiment-agent loop against itself
	agentLastRun     time.Time
	agentNote        string // last experiment-agent pass summary, rendered on the home surface
	policyFile       string // operator-configured resulting policy, never a client path
}

// dataSource is the current view over the agent's data. In live mode the
// underlying snapshot file is re-checked on every request and reloaded
// (stats, trends, policy report, and a review queue re-seeded with the
// persisted verdicts) when its mtime changes; in fixture mode it is static.
type dataSource struct {
	mu       sync.Mutex
	dataDir  string
	stateDir string
	livePath string // "" = fixture mode
	lastSync time.Time
	verdicts *verdicts.Store

	st    *store.Store
	surf  quality.Surface
	src   quality.SourceInfo
	rep   policy.Report
	trend trends.View
	queue *review.Queue
}

func main() {
	dataDir := envOr("DATA_DIR", "data")
	tmplDir := envOr("TEMPLATE_DIR", "templates")
	staticDir := envOr("STATIC_DIR", "static")
	addr := envOr("ADDR", ":8080")

	ad, err := adapters.Get(envOr("SEKATS_ADAPTER", poker.Name))
	if err != nil {
		log.Fatalf("adapter: %v", err)
	}

	ds, err := newDataSource(dataDir, ad)
	if err != nil {
		log.Fatalf("failed to load data: %v", err)
	}

	tmpl, err := parseTemplates(filepath.Join(tmplDir, "*.html"))
	if err != nil {
		log.Fatalf("failed to parse templates: %v", err)
	}

	threshold := 3
	if v := os.Getenv("SEKATS_PROMOTE_THRESHOLD"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			threshold = n
		}
	}

	a := &app{
		tmpl:    tmpl,
		dataDir: dataDir,
		adapter: ad,
		data:    ds,
		vStore:  ds.verdicts,
		promos: promotion.NewStore(
			filepath.Join(ds.stateDir, "pattern_rejections.json"),
			filepath.Join(ds.stateDir, "policy_drafts.json"),
			ad.NewDraft,
		),
		promoteThreshold: threshold,
		rollouts:         flags.NewStore(filepath.Join(ds.stateDir, "flagsmith_rollouts.json")),
		flagger:          flags.NewClient(flags.ConfigFromEnv()),
		attests:          attest.NewStore(filepath.Join(ds.stateDir, "attestations.json")),
		attestExplorer:   envOr("SEKATS_EXPLORER", "https://monadscan.com"),
		attestContract:   os.Getenv("SEKATS_ATTEST_CONTRACT"),
		juryContract:     os.Getenv("SEKATS_JURY_CONTRACT"),
		publicRPC:        envOr("SEKATS_PUBLIC_RPC", "https://rpc.monad.xyz"),
		treasury:         monad.NewTreasuryReader(envOr("SEKATS_RPC", "https://rpc.monad.xyz"), os.Getenv("SEKATS_AGENT_ADDRESS")),
		policyFile:       os.Getenv("SEKATS_POLICY_FILE"),
	}
	a.enricher = enrich.New(os.Getenv("SEKATS_NANSEN_API_KEY"), dataDir)
	var juryFrom uint64
	if v := os.Getenv("SEKATS_JURY_FROM_BLOCK"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			juryFrom = n
		}
	}
	indexRPC := envOr("SEKATS_INDEX_RPC", a.publicRPC)
	indexClient := monad.NewClient(indexRPC)
	if v := os.Getenv("SEKATS_LOG_CHUNK"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			indexClient.SetLogChunk(n)
		}
	}
	a.juryWatcher = jury.NewWatcher(indexClient, a.juryContract, juryFrom, a.enricher,
		filepath.Join(dataDir, "jury-roster.json"))
	go a.juryWatcher.Start(context.Background())
	if err := a.promos.Load(); err != nil {
		log.Printf("loading promotion state: %v", err)
	}
	if err := a.rollouts.Load(); err != nil {
		log.Printf("loading flagsmith rollout state: %v", err)
	}
	if a.flagger.Config().Configured() && envOr("SEKATS_AGENT_LOOP", "on") != "off" {
		tick := 45 * time.Second
		if v := os.Getenv("SEKATS_AGENT_TICK_SECONDS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 5 {
				tick = time.Duration(n) * time.Second
			}
		}
		go a.experimentAgentLoop(tick)
		log.Printf("experiment agent loop: on (tick %s) — provisions, replays, polls, proposes; humans approve drafts and ship winners", tick)
	}
	if err := a.attests.Load(); err != nil {
		log.Printf("loading attestations: %v", err)
	}
	if anch, err := attest.FromEnv(); err != nil {
		log.Printf("attestation: %v", err)
	} else if anch != nil {
		a.anchorer = anch
		log.Printf("attestation: anchoring on %s via %s", anch.ChainName(), anch.Contract())
	} else {
		log.Printf("attestation: no signer configured — on-chain anchoring disabled")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleHome)
	mux.HandleFunc("/policy", a.handlePolicy)
	mux.HandleFunc("/review", a.handleReview)
	mux.HandleFunc("/review/", a.handleReviewAction)
	mux.HandleFunc("/trends", a.handleTrends)
	mux.HandleFunc("/export", a.handleExport)
	mux.HandleFunc("/verdicts", a.handleVerdicts)
	mux.HandleFunc("/promotions", a.handlePromotions)
	mux.HandleFunc("/promotions/", a.handlePromotionAction)
	mux.HandleFunc("/anchors", a.handleAnchors)
	mux.HandleFunc("/api/anchors", a.handleAnchorsJSON)
	mux.HandleFunc("/api/jury", a.handleJury)
	mux.HandleFunc("/api/wallet-labels", a.handleWalletLabels)
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.Dir(staticDir))))

	// Root-level static files (favicon, robots, sitemap, manifest, og image)
	// live in staticDir but must be served at conventional paths.
	for _, name := range []string{
		"favicon.svg", "apple-touch-icon.png", "robots.txt",
		"site.webmanifest", "sitemap.xml", "og.jpg",
	} {
		name := name
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, filepath.Join(staticDir, name))
		})
	}

	log.Printf("sekats listening on %s (data=%s, adapter=%s, source=%s)", addr, dataDir, ad.Name(), ds.src.Kind)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("serve %s: %v", addr, err)
	}
}

func init() {
	adapters.Register(poker.New())
	adapters.Register(summarizer.New())
}

// newDataSource loads fixtures or the live bridge and derives the initial
// screens. Live mode: SEKATS_DB (or the default data/live/arena-poker.sqlite3)
// when the file exists; SEKATS_DB=off forces fixtures.
func newDataSource(dataDir string, ad adapters.Adapter) (*dataSource, error) {
	// Preserve poker's existing state files. Other domains get independent
	// state even when fixtures share DATA_DIR and decision IDs overlap.
	stateDir := dataDir
	if ad.Name() != poker.Name {
		stateDir = filepath.Join(dataDir, "state", ad.Name())
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			return nil, err
		}
	}
	vs := verdicts.NewStore(filepath.Join(stateDir, "verdicts.json"))
	if err := vs.Load(); err != nil {
		log.Printf("loading verdicts: %v", err)
	}
	ds := &dataSource{dataDir: dataDir, stateDir: stateDir, verdicts: vs}

	dbPath := ""
	loader, supportsLive := ad.(adapters.LiveAdapter)
	switch v := os.Getenv("SEKATS_DB"); {
	case v == "off":
		// operator forced fixture mode; no auto-detect
	case !supportsLive:
		if v != "" {
			return nil, fmt.Errorf("adapter %s does not support SEKATS_DB; use SEKATS_DB=off", ad.Name())
		}
	case v != "":
		dbPath = v
	default:
		// unset: auto-detect a synced snapshot in data/live/
		if p := filepath.Join(dataDir, loader.DefaultLiveFile()); statOK(p) {
			dbPath = p
		}
	}

	if dbPath != "" {
		if st, info, err := loader.LoadLive(dbPath); err != nil {
			log.Printf("live bridge: %v — falling back to frozen fixtures", err)
		} else {
			fi, _ := os.Stat(dbPath)
			ds.livePath = dbPath
			if fi != nil {
				ds.lastSync = fi.ModTime()
			}
			ds.st = st
			ds.src = sourceInfoLive(info)
			log.Printf("live bridge: read-only %s (latest decision #%d)", dbPath, info.LatestDecisionID)
			ds.rebuild(ad)
			return ds, nil
		}
	}

	st, err := ad.LoadFixtures(dataDir)
	if err != nil {
		return nil, err
	}
	ds.st = st
	fi, _ := os.Stat(filepath.Join(dataDir, "quality_stats.json"))
	freshness := "frozen export"
	if fi != nil {
		freshness = "frozen export, file date " + fi.ModTime().UTC().Format("2006-01-02")
	}
	latestID := int64(0)
	for _, d := range st.Quality.DisagreementsSample {
		if d.DecisionID > latestID {
			latestID = d.DecisionID
		}
	}
	for _, d := range st.Decisions.RecentDecisions {
		if d.ID > latestID {
			latestID = d.ID
		}
	}
	if st.Synthetic {
		freshness = "synthetic offline fixture, not production activity"
	}
	ds.src = quality.SourceInfo{
		Kind: "fixture", Freshness: freshness, LatestDecisionID: latestID,
		Synthetic: st.Synthetic, SupportsLive: supportsLive,
	}
	ds.rebuild(ad)
	return ds, nil
}

func statOK(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func sourceInfoLive(info *live.SourceInfo) quality.SourceInfo {
	return quality.SourceInfo{
		Kind:             "live",
		Freshness:        "synced " + info.SyncedAt.UTC().Format("2006-01-02 15:04 MST"),
		LatestDecisionID: info.LatestDecisionID,
		LatestDecisionAt: info.LatestDecisionAt.Format("2006-01-02 15:04 UTC"),
		SupportsLive:     true,
	}
}

// rebuild re-derives every screen from the current store, re-seeding the
// review queue with the persisted verdicts. Caller holds ds.mu.
func (ds *dataSource) rebuild(ad adapters.Adapter) {
	ds.surf = quality.Build(ds.st.Quality)
	if rep, err := policy.Run(ad, ds.dataDir, ds.st.Decisions.RecentDecisions); err != nil {
		log.Printf("policy rules: %v", err)
		ds.rep = policy.Report{TotalDecisions: len(ds.st.Decisions.RecentDecisions)}
	} else {
		ds.rep = rep
	}
	ds.trend = trends.Build(ds.st.Decisions.PolicySuggestions, ds.st.Quality)
	ds.queue = review.NewQueue(ds.st.Quality.DisagreementsSample, ad.Labels())
	for _, e := range ds.verdicts.All() {
		ds.queue.SetVerdict(e.DecisionID, review.Verdict(e.Verdict))
	}
}

// Refresh re-checks the live snapshot (mtime) and reloads if it changed.
// Safe to call on every request; a no-op in fixture mode. Failures keep
// the previous data — a half-written sync file must never blank the UI.
func (ds *dataSource) Refresh(ad adapters.Adapter) {
	if ds.livePath == "" {
		return
	}
	fi, err := os.Stat(ds.livePath)
	if err != nil {
		return
	}
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.lastSync.Equal(fi.ModTime()) {
		return
	}
	loader, ok := ad.(adapters.LiveAdapter)
	if !ok {
		return
	}
	st, info, err := loader.LoadLive(ds.livePath)
	if err != nil {
		log.Printf("live bridge refresh: %v — keeping previous data", err)
		return
	}
	ds.lastSync = fi.ModTime()
	ds.st = st
	ds.src = sourceInfoLive(info)
	log.Printf("live bridge: refreshed (latest decision #%d)", info.LatestDecisionID)
	ds.rebuild(ad)
}

// Snapshot returns a consistent read of the current screens.
func (ds *dataSource) Snapshot() (*store.Store, quality.Surface, quality.SourceInfo, policy.Report, trends.View, *review.Queue) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.st, ds.surf, ds.src, ds.rep, ds.trend, ds.queue
}

func (a *app) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	a.data.Refresh(a.adapter)
	_, surf, src, _, _, _ := a.data.Snapshot()
	staged, approved, _ := a.promos.Counts()
	treasury := a.treasury.Snapshot(r.Context())
	var agentLabels enrich.Result
	if treasury.Status == "ready" {
		agentLabels = a.enricher.Lookup(r.Context(), treasury.Address)
	}
	a.renderPage(w, "page-home", "Quality Surface", struct {
		Surface    quality.Surface
		Source     quality.SourceInfo
		Treasury   monad.Treasury
		Agent      string
		WalletInfo enrich.Result
		Rollouts   []flags.Rollout
		AgentNote  string
		Promotions struct {
			Staged   int
			Approved int
			Anchored int
			AnchorOn bool
		}
	}{
		Surface:    surf,
		Source:     src,
		Treasury:   treasury,
		Agent:      agentName(a.adapter),
		WalletInfo: agentLabels,
		Rollouts:   a.allRollouts(),
		AgentNote:  a.agentNote,
		Promotions: struct {
			Staged   int
			Approved int
			Anchored int
			AnchorOn bool
		}{Staged: staged, Approved: approved, Anchored: a.attests.AnchoredCount(), AnchorOn: a.anchorer != nil},
	})
}

func (a *app) handlePolicy(w http.ResponseWriter, r *http.Request) {
	a.data.Refresh(a.adapter)
	_, _, _, rep, _, _ := a.data.Snapshot()
	a.renderPage(w, "page-policy", "Policy-as-ACs", struct {
		Report     policy.Report
		PolicyFile string
		Labels     store.Labels
	}{Report: rep, PolicyFile: a.adapter.PolicyFile(), Labels: a.adapter.Labels()})
}

// reviewRow wraps a queue item with the permissionless juror-verdict
// wiring: JuryKey is the contract's bytes32 key for this decision.
type reviewRow struct {
	review.Item
	JuryKey string
	JuryOn  bool
}

// juryView is the page-level contract wiring for juror verdicts —
// everything the browser needs to send and read its own transaction.
type juryView struct {
	On       bool
	Contract string
	RPC      string
	ChainID  string // decimal chain id
	Explorer string
}

func (a *app) jury() juryView {
	return juryView{
		On:       a.juryContract != "",
		Contract: a.juryContract,
		RPC:      a.publicRPC,
		ChainID:  envOr("SEKATS_CHAIN_ID", "143"),
		Explorer: strings.TrimRight(a.attestExplorer, "/"),
	}
}

func (a *app) rowFor(it review.Item) reviewRow {
	return reviewRow{Item: it, JuryKey: fmt.Sprintf("0x%x", attest.DecisionKey(it.DecisionID)), JuryOn: a.juryContract != ""}
}

func (a *app) handleReview(w http.ResponseWriter, r *http.Request) {
	a.data.Refresh(a.adapter)
	_, _, _, _, _, queue := a.data.Snapshot()
	pending, accepted, rejected := queue.Counts()
	items := queue.All()
	rows := make([]reviewRow, len(items))
	for i, it := range items {
		rows[i] = a.rowFor(it)
	}
	a.renderPage(w, "page-review", "Review Queue", struct {
		Items    []reviewRow
		Pending  int
		Accepted int
		Rejected int
		Jury     juryView
	}{
		Items:    rows,
		Pending:  pending,
		Accepted: accepted,
		Rejected: rejected,
		Jury:     a.jury(),
	})
}

// handleReviewAction handles POST /review/{id}/accept and
// POST /review/{id}/reject, returning the updated row partial for htmx to
// swap in place. Also persists the verdict via the verdicts store, and on
// a rejection feeds the pattern bucket — which auto-drafts a policy edit
// when a repeated pattern crosses the threshold.
func (a *app) handleReviewAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "review" {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		http.Error(w, "invalid decision id", http.StatusBadRequest)
		return
	}

	var verdict review.Verdict
	switch parts[2] {
	case "accept":
		verdict = review.VerdictAccepted
	case "reject":
		verdict = review.VerdictRejected
	default:
		http.NotFound(w, r)
		return
	}

	a.data.Refresh(a.adapter)
	_, _, _, _, _, queue := a.data.Snapshot()

	if !queue.SetVerdict(id, verdict) {
		http.NotFound(w, r)
		return
	}

	// Persist the verdict so it survives restarts and feeds the /verdicts report.
	if err := a.vStore.Record(id, string(verdict)); err != nil {
		log.Printf("persist verdict: %v", err)
	}

	// Rejection side of the loop: bucket the pattern and maybe draft.
	var drafted *engine.Draft
	if verdict == review.VerdictRejected {
		if drafted = a.recordPatternRejection(id); drafted != nil {
			log.Printf("promotion: draft %s staged for pattern %q", drafted.ID, drafted.PatternKey)
		}
	}

	var item review.Item
	for _, it := range queue.All() {
		if it.DecisionID == id {
			item = it
			break
		}
	}
	pending, accepted, rejected := queue.Counts()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	err = a.tmpl.ExecuteTemplate(w, "review-action-response", struct {
		Item   reviewRow
		Counts struct {
			Pending  int
			Accepted int
			Rejected int
		}
		Draft *engine.Draft
	}{
		Item: a.rowFor(item),
		Counts: struct {
			Pending  int
			Accepted int
			Rejected int
		}{Pending: pending, Accepted: accepted, Rejected: rejected},
		Draft: drafted,
	})
	if err != nil {
		log.Printf("render review-action-response: %v", err)
	}
}

// recordPatternRejection buckets one rejected disagreement under the
// adapter's pattern key and records it durably. Returns the auto-drafted
// policy edit, if this rejection crossed the threshold.
func (a *app) recordPatternRejection(id int64) *engine.Draft {
	_, _, _, _, _, queue := a.data.Snapshot()
	var row review.Item
	for _, it := range queue.All() {
		if it.DecisionID == id {
			row = it
			break
		}
	}
	if row.DecisionID == 0 {
		return nil
	}
	normalized := row.Review()
	key := a.adapter.PatternKey(normalized)
	ev := engine.Evidence{
		DecisionID:  id,
		Phase:       normalized.Phase,
		ContextCode: normalized.ContextCode,
		OurAction:   row.OurAction,
		LLMAction:   row.LLMAction,
		Pot:         row.Pot,
		Rationale:   engine.ExtractRationale(row.ResponseText),
		RecordedAt:  time.Now().UTC(),
	}
	return a.promos.RecordRejection(key, ev, a.promoteThreshold)
}

// handleTrends renders the /trends screen with the suggestion timeline and
// disagreement-action matrix.
func (a *app) handleTrends(w http.ResponseWriter, r *http.Request) {
	a.data.Refresh(a.adapter)
	_, _, _, _, trend, _ := a.data.Snapshot()
	a.renderPage(w, "page-trends", "Trends", trend)
}

func (a *app) allRollouts() []flags.Rollout {
	if a.rollouts == nil {
		return nil
	}
	return a.rollouts.All()
}

func (a *app) rolloutState(draftID string) (flags.Rollout, bool) {
	if a.rollouts == nil {
		return flags.Rollout{}, false
	}
	return a.rollouts.Get(draftID)
}

func (a *app) replayInputs(d engine.Draft) []flags.ReplayInput {
	_, _, _, _, _, queue := a.data.Snapshot()
	items := queue.All()
	inputs := make([]flags.ReplayInput, 0, len(items)+len(d.Evidence))
	seen := make(map[int64]bool)
	for _, item := range items {
		if seen[item.DecisionID] {
			continue
		}
		var correct string
		switch item.Verdict {
		case review.VerdictAccepted:
			correct = item.OurAction
		case review.VerdictRejected:
			correct = item.LLMAction
		default:
			// Pending rows have no human label. Treating them as non-conversions
			// would manufacture evidence against both variants, so exclude them.
			continue
		}
		seen[item.DecisionID] = true
		normalized := item.Review()
		candidateAction := item.OurAction
		if a.adapter.PatternKey(normalized) == d.PatternKey {
			// The draft is pattern-scoped: outside that pattern the candidate is
			// byte-for-byte the current policy, not a blanket shadow-LLM copy.
			candidateAction = item.LLMAction
		}
		inputs = append(inputs, flags.ReplayInput{
			DecisionID: item.DecisionID, Phase: normalized.Phase, ContextCode: normalized.ContextCode,
			Pot: item.Pot, OriginalAction: item.OurAction, CandidateAction: candidateAction, CorrectAction: correct,
		})
	}
	for _, ev := range d.Evidence {
		if seen[ev.DecisionID] {
			continue
		}
		inputs = append(inputs, flags.ReplayInput{
			DecisionID: ev.DecisionID, Phase: ev.Phase, ContextCode: ev.ContextCode,
			Pot: ev.Pot, OriginalAction: ev.OurAction, CandidateAction: ev.LLMAction, CorrectAction: ev.LLMAction,
		})
	}
	return inputs
}

// provisionRollout is the approval side effect required by TGGLEWARS: human
// approval creates/starts a small Flagsmith experiment. Every failure is
// durable state on the draft card, never a hidden hard dependency of approval.
func (a *app) provisionRollout(ctx context.Context, d engine.Draft, force bool) {
	if a.rollouts == nil || a.flagger == nil || d.Status != engine.DraftApproved {
		return
	}
	r, _ := a.rollouts.Get(d.ID)
	if r.DraftID == "" {
		r = flags.Rollout{DraftID: d.ID, FlagName: flags.FlagName(d.ID)}
	}
	if r.Status == flags.StatusRunning && len(r.Rows) > 0 && !(force && r.Summary.ExposureSent == 0) {
		if force && r.Summary.ExposureSent > 0 && a.cohortGrew(d, r) {
			// The adjudicated cohort gained rows since the last batch. Re-replay
			// with dedup: previously exposed identities are evaluated and counted
			// locally but their events are not re-sent, so conversions never
			// double-count in the warehouse.
			a.replayRollout(ctx, d, &r)
		}
		a.refreshRolloutResults(ctx, &r)
		if err := a.rollouts.Put(r); err != nil {
			log.Printf("persist rollout %s: %v", d.ID, err)
		}
		return
	}
	r.RolloutPercent = a.flagger.Config().RolloutPercent
	r.CandidatePercent = a.flagger.Config().CandidatePercent
	if !a.flagger.Config().Configured() {
		r.Status = flags.StatusNotConfigured
		r.Error = "Flagsmith is not configured; approval remains valid. Set FLAGSMITH_API_TOKEN, FLAGSMITH_PROJECT_ID, FLAGSMITH_ENVIRONMENT_KEY, and FLAGSMITH_SERVER_ENVIRONMENT_KEY, then use Retry rollout."
		if err := a.rollouts.Put(r); err != nil {
			log.Printf("persist rollout %s: %v", d.ID, err)
		}
		return
	}

	runCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	provisioned, err := a.flagger.ProvisionExperiment(runCtx, d)
	cancel()
	if err != nil {
		r.Status = flags.StatusError
		r.Error = err.Error()
		log.Printf("flagsmith rollout %s: %v", d.ID, err)
	} else {
		r.Status = strings.ToLower(provisioned.Experiment.Status)
		if r.Status == "" {
			r.Status = flags.StatusRunning
		}
		r.Error = ""
		r.FeatureID = provisioned.Feature.ID
		r.VariantID = provisioned.Variant.ID
		r.ExperimentID = provisioned.Experiment.ID
		r.AgreementMetricID = provisioned.AgreementMetricID
		r.ViolationMetricID = provisioned.ViolationMetricID
		cfg := a.flagger.Config()
		r.DashboardURL = strings.TrimRight(cfg.DashboardURL, "/") + fmt.Sprintf("/project/%d/environment/%s/experiments/%d", cfg.ProjectID, cfg.EnvironmentKey, provisioned.Experiment.ID)
		if r.Status == flags.StatusRunning && (len(r.Rows) == 0 || r.Summary.ExposureSent == 0) {
			a.replayRollout(ctx, d, &r)
		} else if r.Status != flags.StatusRunning {
			r.Error = "existing Flagsmith experiment is " + r.Status + "; not replaying new exposures"
		}
		a.refreshRolloutResults(ctx, &r)
	}
	if err := a.rollouts.Put(r); err != nil {
		log.Printf("persist rollout %s: %v", d.ID, err)
	}
}

// cohortGrew reports whether the adjudicated replay cohort now covers
// decision rows the rollout's previous batches never evaluated.
func (a *app) cohortGrew(d engine.Draft, r flags.Rollout) bool {
	covered := make(map[int64]bool, len(r.Rows))
	for _, row := range r.Rows {
		covered[row.DecisionID] = true
	}
	for _, in := range a.replayInputs(d) {
		if !covered[in.DecisionID] {
			return true
		}
	}
	return false
}

func (a *app) replayRollout(ctx context.Context, d engine.Draft, r *flags.Rollout) {
	pol, err := a.adapter.LoadPolicy(filepath.Join(a.dataDir, a.adapter.PolicyFile()))
	if err != nil {
		r.Error = "load policy for replay: " + err.Error()
		return
	}
	rules, err := engine.LoadRules(filepath.Join(a.dataDir, a.adapter.RulesFile()))
	if err != nil {
		r.Error = "load rules for replay: " + err.Error()
		return
	}
	sentBefore := map[int64]bool{}
	if r.Summary.ExposureSent > 0 {
		// Only treat identities as sent when a batch previously succeeded;
		// otherwise a failed send would silently drop them forever.
		for _, row := range r.Rows {
			if row.Enrolled {
				sentBefore[row.DecisionID] = true
			}
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	summary, rows, err := a.flagger.RunReplayEx(runCtx, *r, a.replayInputs(d), pol, rules, sentBefore)
	cancel()
	r.Summary, r.Rows = summary, rows
	if err != nil {
		r.Error = err.Error()
		log.Printf("flagsmith replay %s: %v", d.ID, err)
	}
}

func (a *app) refreshRolloutResults(ctx context.Context, r *flags.Rollout) {
	if r.ExperimentID == 0 || !a.flagger.Config().Configured() {
		return
	}
	runCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	// Refresh is asynchronous in Flagsmith Cloud. Errors here are transient and
	// must not mask the locally verified replay evidence.
	_ = a.flagger.RefreshResults(runCtx, r.ExperimentID)
	if results, err := a.flagger.Results(runCtx, r.ExperimentID); err == nil && results != nil {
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

// runSimulatedRollout replays a deterministic simulated cohort (labelled
// simulation, never live traffic) on top of the real labelled rows so the
// experiment crosses Flagsmith's inference floor. The hackathon rules allow
// simulated traffic; the cohort is built from the adjudicated rows themselves
// so every simulated conversion is traceable to a human verdict pattern.
func (a *app) runSimulatedRollout(ctx context.Context, d engine.Draft, r *flags.Rollout) {
	base := a.replayInputs(d)
	if len(base) == 0 {
		r.Error = "no labelled rows to simulate from — adjudicate queue rows first"
		return
	}
	n := a.flagger.Config().SimIdentities
	inputs := flags.SimulateInputs(base, n)
	if len(inputs) == 0 {
		r.Error = "simulated cohort disabled (FLAGSMITH_SIM_IDENTITIES=0)"
		return
	}
	pol, err := a.adapter.LoadPolicy(filepath.Join(a.dataDir, a.adapter.PolicyFile()))
	if err != nil {
		r.Error = "load policy for simulated replay: " + err.Error()
		return
	}
	rules, err := engine.LoadRules(filepath.Join(a.dataDir, a.adapter.RulesFile()))
	if err != nil {
		r.Error = "load rules for simulated replay: " + err.Error()
		return
	}
	runCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	summary, rows, err := a.flagger.RunReplay(runCtx, *r, inputs, pol, rules)
	cancel()
	if err != nil {
		r.Error = err.Error()
		log.Printf("flagsmith simulated replay %s: %v", d.ID, err)
		return
	}
	r.Rows = append(r.Rows, rows...)
	r.Summary.Merge(summary)
	r.Simulated += len(inputs)
	log.Printf("flagsmith simulated replay %s: %d identities, %d enrolled (%d control / %d candidate), %d exposures sent",
		d.ID, summary.Replayed, summary.Enrolled, summary.Total[flags.Control], summary.Total[flags.Candidate], summary.ExposureSent)
}

// assessWin refreshes warehouse results and, when every gate passes (floor,
// win threshold, SRM, violation guardrail), moves the rollout to
// winner_pending_approval with the agent's proposal. The agent proposes; a
// human ships. Returns the proposal text ("" when no win).
func (a *app) assessWin(ctx context.Context, r *flags.Rollout) string {
	a.refreshRolloutResults(ctx, r)
	if r.Status != flags.StatusRunning {
		return ""
	}
	win, why := r.WinAssessment(a.flagger.Config().WinThresholdPct)
	if !win {
		return ""
	}
	r.Status = flags.StatusWinnerPending
	r.Proposal = why
	return why
}

// experimentAgentLoop is the autonomous operator between the two human gates
// (draft approval, winner rollout). Each pass it provisions approved drafts,
// replays labelled + simulated traffic, refreshes warehouse results, and
// proposes a winner — it never ships on its own.
func (a *app) experimentAgentLoop(tick time.Duration) {
	for {
		a.agentPass(context.Background())
		time.Sleep(tick)
	}
}

func (a *app) agentPass(ctx context.Context) {
	if a.flagger == nil || !a.flagger.Config().Configured() {
		return
	}
	a.agentMu.Lock()
	defer a.agentMu.Unlock()
	notes := []string{}
	for _, d := range a.promos.AllDrafts() {
		if d.Status != engine.DraftApproved {
			continue
		}
		r, _ := a.rollouts.Get(d.ID)
		if r.Status == flags.StatusShipped {
			continue
		}
		a.provisionRollout(ctx, d, false)
		r, _ = a.rollouts.Get(d.ID)
		if r.Status != flags.StatusRunning {
			continue
		}
		if !r.FloorMet() && r.Simulated == 0 && a.flagger.Config().SimIdentities > 0 {
			a.runSimulatedRollout(ctx, d, &r)
			notes = append(notes, fmt.Sprintf("%s: replayed %d simulated identities (labelled simulation)", d.ID, a.flagger.Config().SimIdentities))
		}
		if why := a.assessWin(ctx, &r); why != "" {
			notes = append(notes, fmt.Sprintf("%s: WINNER READY — %s — holding for human approval to ship 100%%", d.ID, why))
		}
		if err := a.rollouts.Put(r); err != nil {
			log.Printf("persist rollout %s: %v", d.ID, err)
		}
	}
	a.agentLastRun = time.Now().UTC()
	a.agentNote = strings.Join(notes, "; ")
	if a.agentNote != "" {
		log.Printf("experiment-agent: %s", a.agentNote)
	}
}

// draftCard is the render shape for one policy draft on the promotions
// screen: the draft itself, its pre-rendered patch JSON (shown once
// approved), the adapter's target section, and the on-chain attestation
// state for the draft.
type draftCard struct {
	Draft        engine.Draft
	Patch        string
	Target       string
	Att          attest.Record
	AttOK        bool   // an attestation record exists for this draft
	AnchorOn     bool   // a signer is configured (anchors actually land)
	AttTxURL     string // explorer link for the anchor tx, "" if none
	AttTxShort   string
	AttHashShort string
	Labels       store.Labels
	PolicyFile   string
	Rollout      flags.Rollout
	RolloutOK    bool
	WalletOn     bool
	PolicyOn     bool
}

func (a *app) card(d engine.Draft) draftCard {
	patch, _ := json.MarshalIndent(d.Patch(), "", "  ")
	c := draftCard{
		Draft:      d,
		Patch:      string(patch),
		Target:     a.adapter.PolicyTarget(),
		AnchorOn:   a.anchorer != nil,
		Labels:     a.adapter.Labels(),
		PolicyFile: a.adapter.PolicyFile(),
		WalletOn:   a.signedAnchorer() != nil,
		PolicyOn:   a.signedAnchorer() != nil && a.policyFile != "",
	}
	if rollout, ok := a.rolloutState(d.ID); ok {
		c.Rollout, c.RolloutOK = rollout, true
	}
	if rec, ok := a.attests.For(d.ID); ok {
		c.Att, c.AttOK = rec, true
		if len(rec.DocSHA256) > 16 {
			c.AttHashShort = rec.DocSHA256[:16]
		}
		if rec.TxHash != "" {
			c.AttTxShort = rec.TxHash
			if len(rec.TxHash) > 18 {
				c.AttTxShort = rec.TxHash[:18] + "…"
			}
			c.AttTxURL = strings.TrimRight(a.attestExplorer, "/") + "/tx/" + rec.TxHash
		}
	}
	return c
}

// anchorDraft writes the approved draft's attestation doc hash on-chain
// and records the outcome. No-op when no signer is configured — the
// draft is still approved and the UI says anchoring is off.
func (a *app) anchorDraft(d engine.Draft) {
	if a.anchorer == nil || a.signedAnchorer() != nil || d.Status != engine.DraftApproved {
		return
	}
	if rec, ok := a.attests.For(d.ID); ok && rec.Status == "anchored" {
		return // first approval already anchored; never re-anchor
	}
	doc, err := attest.DocFor(d)
	if err != nil {
		log.Printf("attestation doc: %v", err)
		return
	}
	docBytes, err := doc.CanonicalJSON()
	if err != nil {
		log.Printf("attestation doc marshal: %v", err)
		return
	}
	rec := attest.Record{
		DraftID:   d.ID,
		DocSHA256: fmt.Sprintf("%x", attest.DocHash(docBytes)),
		Chain:     a.anchorer.ChainName(),
		Contract:  a.anchorer.Contract(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	txHash, attester, err := a.anchorer.Anchor(ctx, attest.DraftKey(d.ID), attest.DocHash(docBytes))
	cancel()
	if err != nil {
		rec.Status = "failed"
		rec.Error = err.Error()
		log.Printf("attestation anchor %s: %v", d.ID, err)
	} else {
		now := time.Now().UTC()
		rec.Status = "anchored"
		rec.TxHash = txHash
		rec.Attester = attester
		rec.AnchoredAt = &now
		log.Printf("attestation anchored %s: tx %s on %s", d.ID, txHash, rec.Chain)
	}
	if err := a.attests.Put(rec); err != nil {
		log.Printf("persist attestation: %v", err)
	}
}

// handlePromotions renders the /promotions screen: the staged policy
// edits, the patches approved for application, and the patterns still
// accumulating rejections.
func (a *app) handlePromotions(w http.ResponseWriter, r *http.Request) {
	all := a.promos.AllDrafts()
	cards := make([]draftCard, 0, len(all))
	for _, d := range all {
		cards = append(cards, a.card(d))
	}
	pending, approved, discarded := a.promos.Counts()
	a.renderPage(w, "page-promotions", "Promotion Pipeline", struct {
		Cards     []draftCard
		Pending   int
		Approved  int
		Discarded int
		Threshold int
		Anchored  int
		AnchorOn  bool
		Patterns  []promotion.PatternState
		Target    string
		Agent     string
	}{
		Cards:     cards,
		Pending:   pending,
		Approved:  approved,
		Discarded: discarded,
		Threshold: a.promoteThreshold,
		Anchored:  a.attests.AnchoredCount(),
		AnchorOn:  a.anchorer != nil,
		Patterns:  a.promos.Patterns(),
		Target:    a.adapter.PolicyTarget(),
		Agent:     a.adapter.Agent(),
	})
}

// patchGateOpen decides whether the candidate policy patch may be downloaded
// for a draft. This is the point where the flag stops being decoration: once
// a draft has a Flagsmith rollout, the experiment's outcome — not the human
// approval alone — governs whether the agent's policy change is served.
//
// Rules: no rollout for the draft means the legacy pre-flag path and the
// patch is served. With a rollout, the live flag evaluation decides: the
// candidate variant opens the gate, anything else closes it. Evaluation
// failure closes the gate — a rollout gate must fail closed, never open.
func (a *app) patchGateOpen(ctx context.Context, draftID string) (bool, string) {
	if a.rollouts == nil || !a.flagger.Configured() {
		return true, ""
	}
	r, ok := a.rollouts.Get(draftID)
	if !ok || r.FlagName == "" {
		return true, ""
	}
	eval, err := a.flagger.Evaluate(ctx, r.FlagName, "agent-policy-patcher")
	if err != nil {
		return false, fmt.Sprintf("rollout gate closed: cannot evaluate %s (%v) — a rollout gate fails closed, retry when Flagsmith is reachable", r.FlagName, err)
	}
	if eval.Variant == flags.Candidate || eval.Value == flags.Candidate {
		return true, ""
	}
	state := "the experiment is still measuring"
	if r.Status == flags.StatusShipped {
		state = "the experiment concluded without the candidate earning rollout"
	}
	return false, fmt.Sprintf("rollout gate closed: %s serves %q to the policy patcher — %s. The candidate patch is only served when the flag says candidate; approval is not rollout.", r.FlagName, eval.Value, state)
}

// handlePromotionAction handles POST /promotions/{id}/approve,
// POST /promotions/{id}/discard, POST /promotions/{id}/attest (retry an
// on-chain anchor) — all returning the updated draft card for an htmx
// swap — plus GET /promotions/{id}/patch (the applyable JSON artifact)
// and GET /promotions/{id}/attestation (the byte-stable doc whose
// SHA-256 is anchored on-chain).
func (a *app) handlePromotionAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "promotions" {
		http.NotFound(w, r)
		return
	}
	id := parts[1]
	switch parts[2] {
	case "typed-data", "signature", "applied":
		a.handleSignedApproval(w, r, id, parts[2])
		return
	}

	if r.Method == http.MethodGet {
		d, ok := a.promos.Draft(id)
		if !ok || d.Status != engine.DraftApproved {
			http.NotFound(w, r)
			return
		}
		switch parts[2] {
		case "patch":
			if open, reason := a.patchGateOpen(r.Context(), id); !open {
				http.Error(w, reason, http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.policy-patch.json"`)
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			enc.Encode(d.Patch())
		case "attestation":
			docBytes, err := a.approvalDocument(d)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.attestation.json"`)
			w.Header().Set("X-Sekats-Doc-SHA256", fmt.Sprintf("%x", attest.DocHash(docBytes)))
			w.Write(docBytes)
		default:
			http.NotFound(w, r)
		}
		return
	}

	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	a.approvalMu.Lock()
	defer a.approvalMu.Unlock()
	if a.signedAnchorer() != nil && (parts[2] == "approve" || parts[2] == "attest") {
		http.Error(w, "use Approve with wallet; human signature required", http.StatusConflict)
		return
	}
	var (
		d   engine.Draft
		err error
	)
	switch parts[2] {
	case "approve":
		d, err = a.promos.Approve(id)
		if err == nil {
			a.anchorDraft(d)
			a.provisionRollout(r.Context(), d, false)
		}
	case "attest":
		var ok bool
		d, ok = a.promos.Draft(id)
		if !ok || d.Status != engine.DraftApproved {
			err = fmt.Errorf("draft %s is not approved", id)
		} else {
			a.anchorDraft(d)
		}
	case "experiment":
		var ok bool
		d, ok = a.promos.Draft(id)
		if !ok || d.Status != engine.DraftApproved {
			err = fmt.Errorf("draft %s is not approved", id)
		} else {
			a.provisionRollout(r.Context(), d, true)
		}
	case "simulate":
		var ok bool
		d, ok = a.promos.Draft(id)
		if !ok || d.Status != engine.DraftApproved {
			err = fmt.Errorf("draft %s is not approved", id)
		} else {
			ro, _ := a.rollouts.Get(id)
			if ro.Status != flags.StatusRunning {
				a.provisionRollout(r.Context(), d, false)
				ro, _ = a.rollouts.Get(id)
			}
			if ro.Status == flags.StatusRunning {
				a.runSimulatedRollout(r.Context(), d, &ro)
				a.assessWin(r.Context(), &ro)
				if err := a.rollouts.Put(ro); err != nil {
					log.Printf("persist rollout %s: %v", id, err)
				}
			} else {
				err = fmt.Errorf("rollout for %s is %s, not running", id, ro.Status)
			}
		}
	case "ship":
		// The human approval gate for Round 04: this click is the approval.
		// The experiment agent measured the winner; only a person ships it.
		var ok bool
		d, ok = a.promos.Draft(id)
		if !ok || d.Status != engine.DraftApproved {
			err = fmt.Errorf("draft %s is not approved", id)
		} else {
			ro, rok := a.rollouts.Get(id)
			win, why := ro.WinAssessment(a.flagger.Config().WinThresholdPct)
			if !rok || ro.ExperimentID == 0 || !win {
				err = fmt.Errorf("no measured winner to ship for %s (status %q)", id, ro.Status)
			} else {
				runCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
				completed, cerr := a.flagger.CompleteExperiment(runCtx, ro.ExperimentID, ro.VariantID)
				cancel()
				if cerr != nil {
					ro.Status = flags.StatusError
					ro.Error = cerr.Error()
					_ = a.rollouts.Put(ro)
					err = fmt.Errorf("complete experiment: %w", cerr)
				} else {
					ro.Status = flags.StatusShipped
					ro.ShippedAt = time.Now().UTC()
					ro.Proposal = why
					if completed != nil && completed.Status != "" {
						ro.Status = flags.StatusShipped
					}
					_ = a.rollouts.Put(ro)
					log.Printf("experiment-agent gate passed: human shipped winner for %s — experiment %d completed with rollout_decision=variant (%d) on %s", id, ro.ExperimentID, ro.VariantID, ro.FlagName)
				}
			}
		}
	case "discard":
		d, err = a.promos.Discard(id)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	log.Printf("promotion: draft %s %s", d.ID, d.Status)

	// Re-render the card in place, with the counts updated out of band.
	pending, approved, discarded := a.promos.Counts()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.tmpl.ExecuteTemplate(w, "promotion-card-response", struct {
		Card   draftCard
		Counts struct {
			Pending   int
			Approved  int
			Discarded int
			Threshold int
			Anchored  int
			AnchorOn  bool
		}
	}{
		Card: a.card(d),
		Counts: struct {
			Pending   int
			Approved  int
			Discarded int
			Threshold int
			Anchored  int
			AnchorOn  bool
		}{Pending: pending, Approved: approved, Discarded: discarded, Threshold: a.promoteThreshold, Anchored: a.attests.AnchoredCount(), AnchorOn: a.anchorer != nil},
	}); err != nil {
		log.Printf("render promotion-card-response: %v", err)
	}
}

// handleExport serves the current review queue state as downloadable JSON.
// GET without ?download=true shows a preview page; ?download=true triggers
// a file download.
func (a *app) handleExport(w http.ResponseWriter, r *http.Request) {
	a.data.Refresh(a.adapter)
	_, _, _, _, _, queue := a.data.Snapshot()
	items := queue.All()
	pending, accepted, rejected := queue.Counts()

	exportData := struct {
		ExportedAt string           `json:"exported_at"`
		Pending    int              `json:"pending"`
		Accepted   int              `json:"accepted"`
		Rejected   int              `json:"rejected"`
		Items      []exportItemJSON `json:"items"`
	}{
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Pending:    pending,
		Accepted:   accepted,
		Rejected:   rejected,
		Items:      toExportJSON(items),
	}

	if r.URL.Query().Get("download") == "true" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="sekats-verdict-report.json"`)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(exportData)
		return
	}

	// Serve a page with a raw JSON preview and a download link.
	htmlContent := `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<title>Verdict Export — Sekats</title>
<style>
  body{background:#0f1115;color:#e6e8ec;font-family:sans-serif;margin:0;padding:32px;}
  a{color:#6ee7b7;}
  pre{background:#171a21;border:1px solid #2a2e38;border-radius:8px;padding:16px;font-size:12px;overflow:auto;max-height:60vh;}
</style></head><body>
<h1>Verdict Export</h1>
<p>Download: <a href="?download=true">sekats-verdict-report.json</a></p>
<pre>` + escapeHTML(mustMarshal(exportData)) + `</pre>
</body></html>`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(htmlContent))
}

// handleVerdicts renders the human adjudication report as a formatted HTML
// page built from the persisted verdicts and the disagreement rows.
func (a *app) handleVerdicts(w http.ResponseWriter, r *http.Request) {
	a.data.Refresh(a.adapter)
	st, _, src, _, _, _ := a.data.Snapshot()
	reportMarkdown, _ := verdicts.BuildReport(st.Quality.DisagreementsSample, a.vStore.All(), a.adapter.Labels())
	// Render markdown as plain text in a pre tag for simplicity; a full
	// markdown-to-HTML renderer would be overkill for a console screen.
	a.renderPage(w, "page-verdicts", "Verdict Report", struct {
		Report    string
		Source    string
		Generated string
	}{reportMarkdown, src.Kind, time.Now().UTC().Format("2006-01-02 15:04 UTC")})
}

// exportItemJSON is the serialisable shape for one review item.
type exportItemJSON struct {
	Phase          string          `json:"phase,omitempty"`
	ContextCode    string          `json:"context_code,omitempty"`
	Inputs         json.RawMessage `json:"inputs,omitempty"`
	AgentRationale string          `json:"agent_rationale,omitempty"`
	Outcome        string          `json:"outcome,omitempty"`
	DecisionID     int64           `json:"decision_id"`
	HandCode       string          `json:"hand_code,omitempty"`
	Street         string          `json:"street,omitempty"`
	Pot            *float64        `json:"pot,omitempty"`
	OurAction      string          `json:"our_action"`
	LLMAction      string          `json:"llm_action"`
	Response       string          `json:"llm_response"`
	Verdict        string          `json:"verdict"`
}

func toExportJSON(items []review.Item) []exportItemJSON {
	out := make([]exportItemJSON, len(items))
	for i, it := range items {
		out[i] = exportItemJSON{
			Phase:          it.Phase,
			ContextCode:    it.ContextCode,
			Inputs:         it.Inputs,
			AgentRationale: it.AgentRationale,
			Outcome:        it.Outcome,
			DecisionID:     it.DecisionID,
			HandCode:       it.HandCode,
			Street:         it.Street,
			OurAction:      it.OurAction,
			LLMAction:      it.LLMAction,
			Response:       it.ResponseText,
			Verdict:        string(it.Verdict),
		}
		if it.Labels.Metric != "" || it.HandCode != "" || it.Street != "" {
			// Preserve the legacy poker export, including zero-valued pots.
			pot := it.Pot
			out[i].Pot = &pot
		}
	}
	return out
}

func escapeHTML(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;").Replace(s)
}

func mustMarshal(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// renderPage executes the named page-content template into a buffer, then
// wraps that HTML in the shared layout. Rendering in two passes (rather
// than one template with a dynamic {{template}} name) avoids every page's
// "body" block colliding in the shared template.ParseGlob namespace.
func (a *app) renderPage(w http.ResponseWriter, pageTemplate, title string, pageData any) {
	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, pageTemplate, pageData); err != nil {
		log.Printf("render %s: %v", pageTemplate, err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	err := a.tmpl.ExecuteTemplate(w, "layout", struct {
		Title string
		Body  template.HTML
	}{Title: title, Body: template.HTML(buf.String())})
	if err != nil {
		log.Printf("render layout: %v", err)
		http.Error(w, "render error", http.StatusInternalServerError)
	}
}

func agentName(ad adapters.Adapter) string {
	if ad == nil {
		return ""
	}
	return ad.Agent()
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// parseTemplates loads the template set with the shared FuncMap; tests use the
// same entry point so rendering paths never drift.
func parseTemplates(glob string) (*template.Template, error) {
	return template.New("sekats").Funcs(template.FuncMap{
		"cards": cardTiles,
		"lower": strings.ToLower,
	}).ParseGlob(glob)
}

var cardRanks = map[byte]bool{
	'A': true, 'K': true, 'Q': true, 'J': true, 'T': true,
	'9': true, '8': true, '7': true, '6': true, '5': true,
	'4': true, '3': true, '2': true,
}

// cardTiles renders a poker hand code like "KTo" or "K5s" as two mini card
// faces. Suits are not stored in the data, so they are assigned
// deterministically: suited codes share spades; offsuit codes and pairs get a
// black/red split. Non-poker context codes fall back to plain text.
func cardTiles(code string) template.HTML {
	c := strings.ToUpper(strings.TrimSpace(code))
	if len(c) < 2 || !cardRanks[c[0]] || !cardRanks[c[1]] {
		return template.HTML(`<span class="hand-code">` + template.HTMLEscapeString(code) + `</span>`)
	}
	s2 := "♥"
	if len(c) >= 3 && c[2] == 'S' {
		s2 = "♠"
	}
	red := ""
	if s2 == "♥" || s2 == "♦" {
		red = " red"
	}
	return template.HTML(fmt.Sprintf(
		`<span class="hand"><span class="mcard"><b>%c</b><i>♠</i></span><span class="mcard%s"><b>%c</b><i>%s</i></span></span>`,
		c[0], red, c[1], s2))
}
