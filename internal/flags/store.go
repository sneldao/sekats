package flags

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	StatusNotConfigured = "not_configured"
	StatusError         = "error"
	StatusRunning       = "running"
	StatusPaused        = "paused"
	// StatusWinnerPending means the experiment agent has measured a winner
	// above the ship threshold with guardrails clean and is holding for the
	// human approval gate. StatusShipped means a human approved and the
	// candidate variant was rolled to 100% on the same flag.
	StatusWinnerPending = "winner_pending_approval"
	StatusShipped       = "shipped"
	StatusRetired = "retired"
)

// Rollout is sekats' durable local projection of a Flagsmith experiment. It
// records local replay evidence immediately, even while the warehouse-backed
// significance calculation is still pending.
type Rollout struct {
	DraftID           string        `json:"draft_id"`
	FlagName          string        `json:"flag_name"`
	Status            string        `json:"status"`
	Error             string        `json:"error,omitempty"`
	FeatureID         int           `json:"feature_id,omitempty"`
	VariantID         int           `json:"variant_id,omitempty"`
	ExperimentID      int           `json:"experiment_id,omitempty"`
	AgreementMetricID int           `json:"agreement_metric_id,omitempty"`
	ViolationMetricID int           `json:"violation_metric_id,omitempty"`
	DashboardURL      string        `json:"dashboard_url,omitempty"`
	RolloutPercent    float64       `json:"rollout_percent,omitempty"`
	CandidatePercent  float64       `json:"candidate_percent,omitempty"`
	Summary           ReplaySummary `json:"summary"`
	Rows              []ReplayRow   `json:"rows,omitempty"`
	Results           *Results      `json:"results,omitempty"`
	CandidateWinPct   float64       `json:"candidate_win_pct,omitempty"`
	CandidateWinOK    bool          `json:"candidate_win_ok,omitempty"`
	Simulated         int           `json:"simulated,omitempty"` // simulated identities replayed (labelled simulation, never live traffic)
	Proposal          string        `json:"proposal,omitempty"`  // agent's win assessment / ship proposal awaiting human approval
	ShippedAt         time.Time     `json:"shipped_at,omitempty"`
	RetiredAt  time.Time `json:"retired_at,omitempty"`
	CreatedAt         time.Time     `json:"created_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

type ReplayRow struct {
	DecisionID   int64  `json:"decision_id"`
	Identifier   string `json:"identifier"`
	Variant      string `json:"variant"`
	Enrolled     bool   `json:"enrolled"`
	ShadowAction string `json:"shadow_action"`
	Agree        bool   `json:"agree"`
	Violations   int    `json:"violations"`
	ExperimentID int    `json:"experiment_id,omitempty"`
	Source       string `json:"source"`
	Error        string `json:"error,omitempty"`
}

type ReplaySummary struct {
	Replayed     int            `json:"replayed"`
	Enrolled     int            `json:"enrolled"`
	ExposureSent int            `json:"exposure_sent"`
	Agree        map[string]int `json:"agree"`
	Violations   map[string]int `json:"violations"`
	Total        map[string]int `json:"total"`
	Errors       int            `json:"errors"`
	LastReplayAt time.Time      `json:"last_replay_at,omitempty"`
}

func emptySummary() ReplaySummary {
	return ReplaySummary{
		Agree:      map[string]int{Control: 0, Candidate: 0},
		Violations: map[string]int{Control: 0, Candidate: 0},
		Total:      map[string]int{Control: 0, Candidate: 0},
	}
}

// Merge adds another replay batch's counts into this summary (used when a
// simulated cohort is replayed on top of the real labelled rows).
func (s *ReplaySummary) Merge(o ReplaySummary) {
	if s.Agree == nil || s.Violations == nil || s.Total == nil {
		*s = emptySummary()
	}
	s.Replayed += o.Replayed
	s.Enrolled += o.Enrolled
	s.ExposureSent += o.ExposureSent
	s.Errors += o.Errors
	for k, v := range o.Total {
		s.Total[k] += v
	}
	for k, v := range o.Agree {
		s.Agree[k] += v
	}
	for k, v := range o.Violations {
		s.Violations[k] += v
	}
	if o.LastReplayAt.After(s.LastReplayAt) {
		s.LastReplayAt = o.LastReplayAt
	}
}

// Store persists rollout projections beside the rest of sekats' state. It is
// JSON rather than a database so operator evidence remains inspectable and
// portable in the hackathon demo.
type Store struct {
	path  string
	mu    sync.Mutex
	rows  map[string]Rollout
	dirty map[string]bool // keys this process actually wrote — only they may overlay disk
}

func NewStore(path string) *Store {
	return &Store{path: path, rows: make(map[string]Rollout)}
}

func (s *Store) Load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var rows map[string]Rollout
	if err := json.Unmarshal(raw, &rows); err != nil {
		return err
	}
	if rows != nil {
		s.rows = rows
	}
	return nil
}

func (s *Store) Get(draftID string) (Rollout, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[draftID]
	return r, ok
}

func (s *Store) All() []Rollout {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Rollout, 0, len(s.rows))
	for _, r := range s.rows {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DraftID < out[j].DraftID })
	return out
}

func (s *Store) Put(r Rollout) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if old, ok := s.rows[r.DraftID]; ok && r.CreatedAt.IsZero() {
		r.CreatedAt = old.CreatedAt
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	if len(r.Summary.Agree) == 0 {
		r.Summary = emptySummary()
	}
	s.rows[r.DraftID] = r
	if s.dirty == nil {
		s.dirty = map[string]bool{}
	}
	s.dirty[r.DraftID] = true
	return s.writeLocked()
}

func (s *Store) writeLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	// Merge with whatever is on disk right now: concurrent flagctl processes
	// each own one draft's key, and a whole-file overwrite of a stale
	// in-memory map clobbers the other's result (observed in practice: a
	// retired experiment flipping back to shipped). Only keys this process
	// actually wrote may overlay disk; everything else yields to disk.
	merged := s.rows
	if existing, err := os.ReadFile(s.path); err == nil {
		onDisk := map[string]Rollout{}
		if json.Unmarshal(existing, &onDisk) == nil && len(onDisk) > 0 {
			merged = map[string]Rollout{}
			for k, v := range onDisk {
				merged[k] = v
			}
			for k, v := range s.rows {
				if s.dirty[k] {
					merged[k] = v
				} else if _, ok := merged[k]; !ok {
					merged[k] = v
				}
			}
		}
	}
	raw, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
