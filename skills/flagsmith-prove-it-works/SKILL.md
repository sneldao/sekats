---
name: flagsmith-prove-it-works
description: Set up a Flagsmith experiment on a code change, measure it, and roll the winner out to everyone — with a human approving before anything ships. Use when asked to A/B test a change, prove a feature works, run an experiment, or roll out a winning variant. Covers the full lifecycle the bare CLI doesn't expose as commands — experiment creation, start, results, and completion — through the CLI's `api` escape hatch.
---

# Prove it works: experiment → measure → ship the winner

A complete Flagsmith experiment loop driven with the Flagsmith CLI. The agent does the mechanical work; a human approves at two gates and nowhere else.

**Non-negotiables:** never start or complete an experiment without explicit human confirmation. Never fabricate traffic or conversions — simulated traffic must be labelled as simulated. A losing or inconclusive result is a valid outcome: report it, do not spin it.

## Token discipline (judged — keep output small)

- Every list/get call uses `--json --jq` to extract only the fields needed. Never paste full API responses into context.
- Idempotent re-entry: before creating anything, check whether it already exists and reuse it. Names are the dedup key.
- Record the token count of your demo run; the track judges it.

## 0. Preflight (once)

```sh
flagsmith config --json          # must resolve org, project, environment
flagsmith auth status            # if not logged in: flagsmith login (human completes browser auth)
```

The environment flag `-e` is the **client-side SDK key**. Experiment endpoints also live under it. Keep `$PROJ` (project id) and `$ENV` (environment key) in shell variables.

## 1. Create the multivariate flag (control vs candidate)

```sh
flagsmith feature create my-change --variants '[
  {"type":"multivariate","value":"control","percentage_allocation":50},
  {"type":"multivariate","value":"candidate","percentage_allocation":50}]' \
  --enabled --json --jq '{id:.id}'
flagsmith feature get my-change --json --jq '.multivariate_options[] | {id, value}'
```

Store the feature id and the candidate variant id — you need both for the experiment and the ship step.

## 2. Warehouse, metrics, experiment — via `flagsmith api`

Cloud's managed warehouse is zero-config. If results reads later fail with a warehouse error, create it once:

```sh
flagsmith api api/v1/environments/$ENV/warehouse-connections/ -F warehouse_type=flagsmith --json --jq '.id'
```

Create two metrics — one primary conversion, one guardrail that must not get worse:

```sh
flagsmith api api/v1/environments/$ENV/experiment-metrics/ \
  -F name="checkout conversion" -F event_name=checkout_completed -F aggregation=mean -F direction=up --json --jq '.id'
flagsmith api api/v1/environments/$ENV/experiment-metrics/ \
  -F name="error rate" -F event_name=error -F aggregation=sum -F direction=down --json --jq '.id'
```

Create the experiment — **but do not start it yet** (starting locks the split):

```sh
flagsmith api api/v1/environments/$ENV/experiments/ \
  -F name=my-change-test -F feature=$FEATURE_ID \
  -F 'experiment_metrics=[{"metric":'$M1',"metric_type":"primary"},{"metric":'$M2',"metric_type":"guardrail"}]' \
  -F 'experiment_rollout={"rollout_percentage":100,"multivariate_feature_state_values":[{"multivariate_feature_option":'$VARIANT_ID',"percentage_allocation":50}]}' \
  --json --jq '.id'
```

## 3. Human gate 1 — then start

Show the human: hypothesis, variants, split, metrics, duration. On explicit yes:

```sh
flagsmith api api/v1/environments/$ENV/experiments/$EXP/start/ -X POST
```

## 4. Instrumentation (the app's job, you verify)

Exposure and conversion events come from the running app, not from you:

- exposure: evaluate the flag per user via the SDK or `flagsmith api --sdk api/v1/identities/?identifier=$USER` — enrolled identities count automatically once the experiment runs.
- conversion: the app emits the metric's `event_name` through the Flagsmith analytics/events API when the outcome happens.

Verify events are landing before polling: re-evaluate a known identity and confirm `metadata.experiment` is present.

## 5. Poll results — honestly

```sh
flagsmith api api/v1/environments/$ENV/experiments/$EXP/results/refresh/ -X POST   # throttled ~5min
flagsmith api api/v1/environments/$ENV/experiments/$EXP/results/ --json \
  --jq '{win_probability: .metrics[0].results, srm: .srm_p_value}'
```

Interpretation rules — do not improvise statistics:

- Below ~50 exposed identities per variant there is no inference: report "collecting data", never guess.
- No positive control mean → no relative lift → no win probability. That is a property of the data, not a bug.
- SRM p < 0.001 means the split itself is untrustworthy: stop, do not ship, investigate assignment.

## 6. Human gate 2 — ship the winner (or don't)

Propose only when every gate passes: floor met on both arms, primary-metric win probability ≥ 95%, SRM clean, guardrail not worse than control. Write the proposal in one paragraph with the actual numbers and let the human decide.

On explicit approval, complete with the winner as the rollout decision — this sets the winning variant to 100% on the same flag:

```sh
flagsmith api api/v1/environments/$ENV/experiments/$EXP/complete/ -X POST \
  -F rollout_decision=variant -F rollout_variant=$WINNING_VARIANT_ID
```

If the human says no, or the candidate lost, complete with `rollout_decision=universal` (control everywhere) or leave the flag as-is and document the loss. Either way: verify.

## 7. Verify the outcome at the edge

```sh
flagsmith evaluate --json --jq '.flags[] | select(.feature.name=="my-change") | .feature_state_value'
```

Every identity should now resolve the shipped value. Report the final state in three lines: what was measured, what the numbers said, what a human decided.

## Failure modes that waste tokens (avoid)

- Creating duplicates on retry — search first, reuse by name.
- Polling results in a tight loop — refresh is throttled; wait minutes, not seconds.
- Reading experiment results without `--jq` — the payload is large and mostly irrelevant.
- Treating "no win probability yet" as a loss — it is the floor, stated plainly.
