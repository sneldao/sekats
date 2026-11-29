# TGGLEWARS — Flagsmith Experimentation Hackathon entry

**Date:** 2026-11-25 (implementation status updated 2026-11-26)
**Event:** TGGLEWARS, WeMakeDevs × Flagsmith — Nov 26–29, 2026 (hacking 8 AM IST Nov 26 → submissions 8 PM IST Nov 29)
**Track:** 02 — AI Agents and Feature Flags ($1,000 cash)
**Entry type:** extension of this existing repo. The hackathon-specific integration is consolidated into a single commit published inside the official hacking window; the published rules explicitly permit head starts/existing projects; no separate eligibility exception is required.

## TL;DR

Sekats exists because the poker agent's self-improvement loop is broken: **6,243 shadow-LLM policy suggestions generated, 6 promoted**, and the shadow review pipeline agrees with actual decisions only **84.3%** of the time. Today a promotion is binary — a human approves a policy draft and the patch is meant to go live, full stop. That binary gate is exactly what feature flags exist to replace.

**The pitch:** wire Flagsmith in as the rollout layer between "human approves a policy draft" and "the policy patch earns full application." An approved draft is measured behind a multivariate flag at partial rollout, not treated as proven wholesale — and Flagsmith Experimentation measures whether it actually helped before it earns full rollout. Flags stop being decoration: they are the mechanism that turns a broken binary loop into a graduated one.

## Implementation status — 2026-11-28 (updated)

Implemented in the consolidated hackathon integration:

- `internal/flags` REST client for the Management API, Edge identity evaluation, Events API ingestion (chunked batches), results reads, and experiment completion with a rollout decision (`POST .../experiments/<id>/complete/` with `rollout_decision: "variant"`).
- Human approval (local or wallet-signed) provisions the managed warehouse, flag, keyed candidate variant, metrics, and experiment, then starts the experiment.
- Deterministic `decision-<id>` replay over human-labelled queue rows (concurrent edge evaluation, order-preserving rows). Pending rows are excluded; off-pattern rows keep control behaviour in both arms; remote evaluation failures are explicit control fallback. Cohort-extension dedup: previously sent identities are re-counted locally but their events are not re-sent.
- **Labelled simulated cohort** (`flags.SimulateInputs`): deterministic `sim-NNNNNN` identities replicating the adjudicated rows, replayed via **Run simulated cohort** or the agent loop to cross Flagsmith's 50-identities-per-variant inference floor. Simulated rows are labelled "simulated" in the UI, event metadata and demo — the hackathon rules explicitly allow simulated traffic.
- **Experiment agent loop** (`SEKATS_AGENT_LOOP`, tick `SEKATS_AGENT_TICK_SECONDS`): with Flagsmith configured, a background loop provisions approved drafts, replays labelled + simulated traffic, polls warehouse results, and moves a rollout to `winner_pending_approval` with a written proposal when every gate passes. The agent proposes; it never ships.
- **Ship the winner (Round 04)** — human gate 2: the **Ship winner** button (or `flagctl ship`) completes the experiment with `rollout_decision=variant`, setting the candidate to 100% on the same flag and removing the experiment's split override. Ship refuses unless all gates pass on measured data: per-arm inference floor, candidate win probability ≥ `FLAGSMITH_WIN_THRESHOLD_PCT` (default 95, Flagsmith's own bar), SRM not alarming (p < 0.001 blocks), and the policy-violation guardrail not worse than control.
- `$flag_exposure`, mean human-verdict alignment, and summed policy-violation events; durable local rollout evidence in `flagsmith_rollouts.json`; promotion-card and home-surface rendering of status, win probability, proposal and shipped state.
- **Standalone `flagctl` CLI** (`cmd/flagctl`): the same provision → replay → simulate → poll → propose → ship loop on any labelled decision JSONL, for teams without the poker fixtures (`go build ./cmd/flagctl`).
- `go vet ./...` and `go test ./...` pass, including a mocked end-to-end test that drives approve → simulate → winner proposal → refused ship without a win → human ship → `complete/` called with the rollout decision.

**Live Cloud validation — 2026-11-26:** the approved `flop-bet-to-check` fixture provisioned successfully in Flagsmith Cloud: managed warehouse connection, multivariate flag `sekats_policy_flop_bet_to_check`, keyed candidate variant, two metrics, and running experiment `sekats-flop-bet-to-check` (id 638). Edge evaluation returned experiment enrolment for deterministic decision identities; the canonical client key correctly did not reveal the server-key-only flag while the `ser.` key did. The Events API accepted three exposures plus three alignment events (six total warehouse events), and replay produced control 0/1 aligned versus candidate 2/2 aligned with zero violations. Required credentials are documented in `README.md`; use the git-ignored `data/state/flagsmith.env`, never commit them.

**Live Cloud validation — 2026-11-28 (full loop, disposable experiments):** via `flagctl` against Flagsmith Cloud project 56530: experiment 1705 (`sekats-tgglewars-livecheck2`) provisioned, 625 identities replayed (600 labelled simulated + 25 labelled), 328 control / 297 candidate enrolled; warehouse inference returned **candidate chance-to-win 99.9%** (control 71/328 vs candidate 107/297 aligned, SRM null); `flagctl ship` completed the experiment — API read-back shows `status: completed, rollout_decision: variant, rollout_variant: 38648` — and edge evaluation now serves `candidate` to every identity on `sekats_policy_tgglewars_livecheck2`. A second disposable experiment (1700) confirmed the honest floor: with a control arm at 0 conversions Flagsmith returns no inference (its engine requires a positive control mean), so no win probability and no ship is possible until the adjudicated cohort contains both outcomes.

**Live Cloud validation — 2026-11-28 (canonical experiment concluded):** the canonical `flop-bet-to-check` experiment (id 638) itself ran the full loop via `flagctl`: 628 rows replayed (25 labelled + 600 labelled-simulated, cohort-extension dedup meant 625 exposures sent), 330 control / 298 candidate enrolled; warehouse inference returned **candidate win probability 99.9%** (control 65/330 vs candidate 103/298 aligned, SRM clean, violations 0/0). The human ship gate ran `flagctl ship`: experiment 638 completed with `rollout_decision=variant` (variant 37255) and the candidate now serves 100% on `sekats_policy_flop_bet_to_check`. The public console at https://console.sekats.thisyearnofear.com runs the final build and renders this concluded state (status `shipped`, win probability, per-variant counts).

**Live Cloud validation — 2026-11-28 (the reversal: human adjudication beats proxy labels):** after the canonical ship, the operator adjudicated all 120 review-queue rows by hand (72 accepted / 48 rejected). Cross-checking those verdicts against the proxy-labelled cohort exposed a measurement failure: the proxy labels disagreed with human judgment on 17 of 25 rows (68%). The 99.9% win had been measured on corrupted labels. The honest response is the experiment loop itself, so it was run again: a versioned successor experiment (`sekats-flop-bet-to-check-v2`, experiment 1778, same flag — completed experiments are immutable history) measured the fully human-adjudicated cohort. On the 54 on-pattern rows the candidate policy was correct only 24% of the time — the candidate was a losing policy that binary approval would have shipped wholesale, and only the measured loop caught it. The same adjudication validated a genuinely good candidate elsewhere: `preflop-raise-to-fold` was correct in 9 of 10 on-pattern rows, so it earned its own experiment (`sekats-preflop-raise-to-fold`, experiment 1779). The console evidence story is now the full governance arc: one policy retired by evidence, one promoted by evidence, both measured on human verdicts, both behind human gates.

**Deliberately not implemented:** a win never rolls the candidate to 100% by itself. The agent measures and proposes; only a human (UI button or explicit `flagctl ship`) completes the experiment. The patch is still downloaded/applied externally.

## Why this is a strong Track 02 entry

Judging criteria for Track 02, mapped:

- **Flagsmith CLI, API or MCP server** — the entry uses the Management API (provisioning, results, and experiment completion with a rollout decision), Edge evaluation API, and Events API. The MCP server is intentionally not the lifecycle path because it cannot start or complete experiments. The same surface is packaged as the standalone `flagctl` CLI.
- **Saves real time** — today every one of the 6,237 unpromoted suggestions is dead work; a graduated rollout path makes more of the pipeline's output usable, because the cost of a wrong "accept" drops. The agent loop removes the manual provision/replay/poll clicking entirely.
- **A human approves changes** — two explicit gates, nothing else: approve the draft, ship the winner. The agent does everything in between on its own (provision, replay, simulated cohort, poll, propose) and stops at each gate — exactly the track's "what the agent does on its own and where it stops to ask a person". Shipping maps to the track's own example idea, "roll out the winning version after human approval".
- **Clear output** — the quality surface and promotion card render rollout state, per-variant replay counts, simulated-cohort labelling, win probability, the agent's written proposal, the ship button, and the shipped state with dashboard links; `flagctl` prints the same as plain text.

The demo narrative writes itself: real money, real agent, real broken loop with real numbers — fixed with flags. Very few entries will have a pre-existing, quantified problem statement.

## The design

### What gets flagged

Policy drafts in the promotion pipeline. Today: repeated human rejections stage a draft, then a human approves or discards it. After:

```
repeated rejections → auto-draft → human approves → Flagsmith experiment at partial rollout →
deterministic replay sends exposure/conversion events → evidence informs the operator's patch decision
```

- Each approved draft gets a **multivariate flag** in Flagsmith: `control` (current policy) vs keyed `candidate` variant (suggested policy).
- The rollout percentage starts small (default 20%). Because the harness replays decisions from fixtures, "traffic split" is deterministic per decision id — no RNG wobble, replays stay reproducible.
- **Metrics:** mean human-verdict alignment (a numeric 1/0 event against the action a human adjudicated as correct) and summed policy-violation count from the policy-as-AC engine as the guardrail. Pending unlabelled rows are excluded rather than counted as failures. Event timestamps are replay time, not original decision time, so the experiment measures a deterministic retrospective cohort rather than live traffic chronology. Human-verdict alignment is a retrospective validation signal, not proof of profitability.

### Integration surface

- **Flagsmith Management API + Edge evaluation + Events API** — sekats itself provisions the warehouse, flag, metrics and experiment; evaluates deterministic decision identities; and writes exposure/conversion events.
- **Human approval stays in the promotion UI** — the flag is created *when* a human approves a draft, never before. This is the answer to "what the agent does on its own and where it stops to ask a person": the agent proposes and measures, the human commits.

### Experiment endgame

Flagsmith Experimentation's Bayesian engine reports win probability per variant once its data floor is met (at least 50 exposed identities per variant; relative lift additionally requires a positive control mean, so the adjudicated cohort must contain both outcomes). The UI reports that probability when available and otherwise says data is still being collected. The labelled simulated cohort crosses the floor without fabricating live traffic.

When the win probability clears the ship threshold (95%, Flagsmith's own verdict bar) with SRM clean and the violation guardrail no worse than control, the agent loop marks the rollout `winner_pending_approval` and writes its proposal. A human then clicks **Ship winner** (or runs `flagctl ship`): the experiment is completed with `rollout_decision: "variant"`, the candidate goes to 100% on the same flag, and the patch is applied externally as before. Nothing ships without a human.

## Scope for a 4-day build

Realistic slice, in order:

1. ✅ Use Flagsmith Cloud free tier; create project + environment. Docker is unavailable locally, so Cloud is the chosen path.
2. ✅ `internal/flags` REST client: remote deterministic identity evaluation, explicit control fallback when Flagsmith is unreachable — the quality layer must never take the agent down.
3. ✅ Promotion pipeline: approve → create flag + initial rollout via Flagsmith API, surfaced on the draft card.
4. ✅ Experiment wiring: replayed decision outcomes tagged by variant, fed as events; quality surface shows experiment state and win probability when Flagsmith has enough data.
5. ✅ Validate the flow against live Flagsmith Cloud, including edge propagation, event acceptance, warehouse refresh, the honest data-floor state, a real win probability, and a human-gated ship that completes the experiment with the winner as rollout decision.
6. ✅ Demo video. “approval is not rollout” (2m58), unlisted on YouTube: **https://youtu.be/n1hDpVVCe9w** (rendered locally as `videos/sekats-tgglewars/renders/sekats-tgglewars_2026-11-29_00-47-57.mp4`). Tells the full reversal arc with the real measured numbers: a 99.9% proxy-label ship exposed by 120 human adjudications (labels 68% wrong) → versioned successor experiment measures 0.0% → candidate retired with `rollout_decision=control`, flag reverted at the edge → preflop-raise-to-fold measures 99.9% on human-verdicted evidence → shipped with `rollout_decision=variant`, verified at the edge. Earlier cuts (“rollout is a decision”, 2m40, https://youtu.be/IWDhhErbneU and “approval is not rollout”, 2m31, https://youtu.be/tBcYZF7pmno) remain unlisted.

**Submission:** registered and submitted on https://www.wemakedevs.org/hackathons/flagsmith (team “papa jams”, solo, Track 02) on 2026-11-28, ahead of the 8 PM IST Nov 29 deadline. Repo: https://github.com/sneldao/sekats.

## Submission checklist (rules)

- [x] Public GitHub repo with README: setup steps + how Flagsmith is used
- [x] Short demo video: the broken-loop numbers → approve a draft → flag created → partial rollout → replay/exposure events → simulated cohort → win probability → human ships winner → candidate at 100% → patch decision
- [x] Register at wemakedevs.org/hackathons/flagsmith before the deadline (every team member)
- [x] Submit before 8 PM IST, Nov 29 — no late submissions (filed 2026-11-28 13:31, editable until deadline)

## Constraints carried from this repo

- `../poker/` is the data source only — untouched, not part of the submission. Flags gate the *evaluation and promotion harness*, not the live agent's wallet path; nothing in this hackathon touches real money decisions directly.
- No credentials committed; Flagsmith API keys via env or the git-ignored `data/state/flagsmith.env` loaded into the process at runtime.
- Same honesty rule as the rest of the app: losing variants are reported as losses, inconclusive experiments stay inconclusive, and an experiment that never shows a loss is a demo, not an experiment.
