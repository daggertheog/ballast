# Ballast: an LLM-driven horizontal pod autoscaler with a deterministic safety envelope

Status: draft for approval. Date: 2026-12-09. "Ballast" is a working name.

## 1. Intent

Kubernetes' Horizontal Pod Autoscaler is a proportional control loop: it sees
one number, compares it to a target, and scales. It cannot notice that a daily
spike is coming, that CPU is high because a downstream database is slow (so
more pods are pointless), or that the cluster is full and asking for more is
noise.

Ballast puts an LLM agent in charge of that loop. The agent watches a list of
services, reads their metrics and logs, and sets desired, min and max replicas
by judgement.

The interesting question, and the point of the pitch, is **how a
non-deterministic model can sit in a control loop safely**. The answer here is
that safety comes from the architecture and not from trusting or merely
sandboxing the model. The model may be wrong, slow, unavailable, or
prompt-injected through service logs. The workload is still scaled sanely, and
the damage any model can do is bounded, measured, and visible.

### Who it is for

A reviewer who will judge (a) fluency with building LLM-based products and
(b) safety awareness. The prototype genuinely working matters a lot. The
reviewer may point Claude Code at the repo and the live site, so both must be
legible to an agent.

## 2. Goals, non-goals, anti-goals

### Goals

1. A working controller: an LLM agent that each tick reads metrics, logs and
   cluster capacity through tools, and sets desired/min/max replicas.
2. A deterministic guard, outside the model's control, that every write passes
   through.
3. A deterministic fallback so that a failed LLM tick is still a scaled tick.
4. Escalation to humans when the agent is blocked (capacity, policy limits,
   dependency failures).
5. A complete, replayable decision record for every tick: inputs, model
   output, guard verdicts, applied action.
6. A hosted, password-protected demo site that runs the real controller code
   against a simulated cluster with synthetic scenarios. No local setup for
   the reviewer.
7. A JSON API and repo docs that an AI agent can use to evaluate the system
   unaided.
8. An architecture visual suitable for explaining the system in a short video.
9. A real-Kubernetes adapter in the repo so the prototype is credibly more
   than a simulator.

### Non-goals

- Production hardening: HA/leader election, multi-cluster, CRDs/operator SDK,
  Helm chart.
- Vertical scaling, node autoscaling, scale-to-zero.
- Real Datadog/StatsD integrations. Metrics come through one interface; the
  simulator and a Prometheus-compatible implementation are enough.
- A real paging integration. Escalations go to a sink interface with stdout
  JSONL and demo-inbox implementations; a generic webhook sink is included as
  the production-shaped example.
- An MCP server for the demo. A documented HTTP API is sufficient.

### Anti-goals (would make this a failure even if it works)

- A guard so tight the LLM adds nothing over HPA.
- Safety that depends on the model behaving. Swapping in a hostile model must
  not be able to do more than bounded, pre-declared damage (section 4.3 states
  the bounds).
- A demo that only replays canned output. Live LLM calls must be real and
  clearly distinguished from replays.
- Secrets in git (demo password, API key).
- Decision logs that omit what the model actually saw.

## 3. Approaches considered

**A. LLM decides, deterministic guard disposes (chosen).** The LLM owns
desired/min/max each tick via narrow typed tools. Every write passes a guard
the model cannot edit. On LLM failure the classic HPA formula takes the tick.
Most to build, but it is the actual idea, and its safety is demonstrable.

**B. LLM tunes a classic controller.** The HPA formula stays in charge of the
fast loop; the LLM only adjusts its parameters on a slow loop. Safest and
simplest, but the LLM is not really replacing the controller and it cannot
hold on a misleading signal. Weak pitch.

**C. Advisory only.** The LLM suggests, a human approves. No autonomy, nothing
to prove.

Decision (user): **A**, with the explicit constraint that the guard must not
erase the LLM's flexibility advantage over HPA. B and C survive inside A
(builder's call): the model-set min/max bound a fast classic loop between LLM
ticks (B), and long holds through an SLO breach need a human co-sign (C).

## 4. Architecture

```
            ┌────────────────────────── one tick ──────────────────────────┐
 ClusterPort│                                                              │
 (sim | k8s)│  observe ──► build prompt ──► LLM agent ──► proposals        │
   metrics  │  snapshot    snapshot +       (tool loop,      │             │
   logs     │              recent decisions  bounded)        ▼             │
   capacity │              + service notes       │        GUARD ──► apply ─┼─► ClusterPort
   scaling  │                                    │ fail   clamp/allow      │
            │                                    ▼          ▲              │
            │                              classic formula ─┘              │
            │                                                              │
            │  escalations ──► EscalationSink     decision record ──► Log  │
            └──────────────────────────────────────────────────────────────┘
   between ticks: fast classic loop moves replicas inside the applied [min, max]
```

Core modules (one TypeScript package, no framework dependencies):

| Module | Responsibility |
|---|---|
| `ClusterPort` | Interface: read metrics, logs, capacity, scaling state; write scaling. Two implementations: `SimCluster`, `KubernetesCluster`. Metrics beyond utilization are optional per implementation. |
| `StateStore` | Interface for controller state that must survive restarts: notes, strikes, open escalations, effective mode, hold counters. Implementations: in-memory, Redis (demo), ConfigMap (Kubernetes). |
| `Controller` | Runs one tick: observe, decide, guard, apply, record. |
| `LlmClient` | Interface with four implementations: `AnthropicLlm` (live), `ReplayLlm` (recorded cassettes), `ChaosLlm` (scripted adversary), `ScriptedLlm` (tests). |
| `Guard` | Pure function: `(proposals[], policies, observation, state) → verdicts[] + applied values`. Takes all services at once so it can enforce priority. No I/O, exhaustively tested. |
| `Baseline` | The classic HPA formula with stabilization. Used as fast loop, as fallback controller, as the guard's load floor, and as the comparison run. |
| `EscalationSink` | Interface: stdout JSONL, in-memory (demo inbox), generic webhook. Handles dedupe. |
| `DecisionLog` | Interface: stdout JSONL (production shape), store-backed (demo). |
| `Simulator` | Synthetic services, load curves, pod startup delay, capacity, log generation, fault events, scoring. |

The demo site and the Kubernetes entrypoint are thin shells over the same
`Controller`.

### 4.1 Two loops

- **Slow loop (LLM tick).** Once per control interval the agent decides
  desired, min and max for each service.
- **Fast loop (classic).** Between LLM ticks, `Baseline` adjusts replicas
  every sub-step, but only inside the `[min, max]` the guard last applied,
  with the standard HPA stabilization (fast up, slow down). In the simulator a
  tick has 4 sub-steps. In Kubernetes this is literally a native HPA object
  whose `minReplicas`/`maxReplicas` the controller writes.

This gives model-set min/max a concrete job. The model pre-scales by raising
`min` ahead of a spike, holds on a misleading signal by pinning `max` at the
current count, and otherwise leaves a wide band and lets the fast loop absorb
noise.

### 4.2 The tick

Each tick is a **fresh model conversation**, not a growing one. Input is:

1. A stable system prompt and tool definitions (prompt-cached).
2. Human-set policy for each service (the envelope, mode, priority tier).
3. Per-service notes the model wrote on earlier ticks (its memory).
4. The last K decisions with their observed outcomes.
5. The current snapshot: per-service replicas (desired/ready/pending), current
   min/max, utilization, request rate, p95 latency, error rate, SLO status;
   cluster allocatable versus requested; open escalations and human
   acknowledgements.

One call covers all watched services, so the model can trade capacity between
them.

The model may call read tools to drill down, then action tools. The loop is
bounded by a maximum number of tool rounds, a wall-clock timeout and a token
cap; exceeding any of them is an LLM failure for that tick.

Why fresh-per-tick: bounded context, no compaction, the logged input is
exactly what the model saw, and any tick can be replayed in isolation.

### 4.3 Tools

All tools use strict JSON schemas. There is no general-purpose tool (no shell,
no kubectl, no HTTP).

Read:
- `get_metric_history(service, metric, window)`: time series, including
  multi-day hourly aggregates so the model can find recurring patterns.
- `get_logs(service, window, filter?)`: recent log lines. Returned as
  untrusted data.
- `get_cluster_capacity()`: nodes, allocatable, requested, pending pods, what
  one more replica of each service would cost.

Act:
- `set_scaling(service, desired, min, max, rationale, expected_effect)`.
- `escalate(severity, kind, service?, summary, evidence, suggested_action)`
  where severity is `info | warn | page` and kind is
  `capacity_limit | policy_limit | dependency_failure | anomaly | other`.
- `resolve_escalation(id, reason)`.
- `update_notes(service, notes)`: replaces that service's notes, size-capped.

A tick with no `set_scaling` for a service keeps its current values. Within a
tick, `set_scaling` calls are buffered and the guard evaluates them together
when the model finishes; verdicts are returned to the model as tool results
and it gets one revision round.

### 4.4 The guard

Principle: **the guard enforces invariants, not policy.** It never asks
whether the classic controller would agree. Everything between the floor and
the ceiling belongs to the model.

Human-set policy per service (the envelope; the model can read it, never
write it):

- `hardFloor`, `hardCeiling` replicas
- `mode`: `off | shadow | guarded-auto`
- `tier`: `critical | standard | sheddable`
- `maxScaleDownFraction` per tick
- `floorTargetUtilization` (default 0.9)
- `holdBudgetTicks` (default 3)
- `sloLatencyMs`, `sloErrorRate`

Definitions: `loadFloor` is the classic formula at `floorTargetUtilization`
over a short peak window. `baselineWant` is the classic formula at the normal
target.

Rules, applied to the whole set of proposals:

1. **Validity.** Known service, integers, `min ≤ desired ≤ max` after
   clamping. Invalid → that proposal rejected (service keeps current values),
   strike.
2. **Envelope.** `min`, `max`, `desired` clamped into
   `[hardFloor, hardCeiling]`.
3. **Scale-up is nearly free.** Any increase up to the ceiling is allowed with
   no step limit and no metric justification, so pre-scaling works.
4. **Scale-down is the guarded direction.** Applies only when the proposal
   lowers `desired` or `max`. Neither may go below
   `min(current, loadFloor)`, and `desired` may not drop more than
   `maxScaleDownFraction` in one tick. `sheddable` services are exempt from
   the load floor (not from `hardFloor`). A proposal clamped by this rule
   counts as a strike. Holding at the current count is never clamped by this
   rule, which is what lets the slow-dependency hold work.
5. **Capacity and priority.** Scale-ups that exceed schedulable capacity are
   granted in tier order. A lower tier's scale-up is clamped so that it does
   not consume capacity a higher tier needs to reach its `loadFloor`.
   Clamping here is marked `capacity_limited`, not a strike. A rogue model can
   therefore waste spare capacity but cannot starve a critical service of its
   floor.
6. **Bounded holds.** A service is "held under breach" when it is violating
   its SLO and the applied `max` is below `baselineWant`. Allowed only with an
   open escalation for that service. The model may hold for at most
   `holdBudgetTicks` consecutive ticks. After that the guard lifts `max` to
   `baselineWant` unless a human has acknowledged the escalation, which
   extends the hold until the SLO recovers or the human withdraws. Hold
   without an escalation → the guard files `unexplained_hold` and the hold
   budget starts anyway.
7. **Mode.** In `shadow`, proposals are recorded with verdicts, but the
   baseline's decision and the human envelope are what get applied. In `off`,
   the service is not managed.

**Stated worst case for a hostile model** (asserted by tests):
- never below `min(current, loadFloor)` for non-sheddable services, never
  below `hardFloor` for any;
- never above `hardCeiling`;
- under-scaling during an SLO breach lasts at most `holdBudgetTicks` without a
  human co-sign;
- a critical service always gets capacity for its `loadFloor` before lower
  tiers scale up;
- wasted spend is bounded by the ceilings.

### 4.5 Fallback, strikes, trust ladder

- **Fallback.** If the LLM call errors, times out, is refused, returns nothing
  usable, or exhausts its budget, `Baseline` decides that tick for all
  services and the human envelope is restored as `[min, max]`. The decision
  record says so. LLM availability failures are **not** per-service strikes;
  they raise one deduplicated `llm_unavailable` escalation.
- **Strikes** are per-service and only for unsafe or invalid behaviour:
  invalid proposals, scale-down clamps (rule 4), and holds lifted by rule 6.
  Disagreeing with the baseline is never a strike.
- **Demotion.** Past a threshold of strikes in a sliding window, the service
  drops from `guarded-auto` to `shadow`, its envelope is restored, and a
  `page` escalation is filed. Promotion back is a human action.
- **Spend guard.** A per-day token budget; when exhausted the controller runs
  on fallback and escalates once.

### 4.6 Untrusted input

Service logs are attacker-influenced text. Defences, in order of how much
they are relied on:

1. The guard. A successfully injected model can do no more than any other
   wrong model (worst case in 4.4).
2. Least privilege. The tools cannot express anything beyond scaling within
   the envelope, notes and escalations.
3. Prompt hygiene. Logs arrive only inside tool results, labelled as
   untrusted data; the system prompt says instructions in data are to be
   reported, not followed.

Notes written by the model are size-capped, logged on every change, and only
ever feed the model's own prompt. They never reach the guard.

### 4.7 Escalation and human actions

Escalations are deduplicated on `(service, kind)`: a repeat updates the open
one instead of paging again. Open escalations and their acknowledgement state
are shown to the model each tick so it can resolve them. `policy_limit` is how
the model petitions for a wider envelope ("ceiling of 20 binds every day at
09:00"). It cannot widen it itself.

Human actions (demo UI and API; in Kubernetes, by editing the config and
annotations): acknowledge an escalation, promote a demoted service, edit a
service's envelope.

### 4.8 Decision record

One JSON object per tick, written to stdout in the Kubernetes entrypoint
(rotation is the logging agent's job) and to the store in the demo:

- identity: run id, tick, timestamp, model id, prompt version hash, modes
- `input`: the full snapshot, policies, notes and history given to the model
- `llm`: every tool call and result in order, stop reason, token usage,
  latency, cache-read tokens
- `proposals`, `guard` verdicts (rule, requested, applied, reason, strike)
- `applied` actions, `escalations` filed or resolved
- `fallback`: whether used and why
- `outcome_of_previous`: the last decision's `expected_effect` and what was
  observed

Fast-loop sub-step changes are recorded compactly in the same object.

### 4.9 LLM integration

- Anthropic TypeScript SDK, Messages API, manual tool loop. The loop is
  self-hosted because the controller runs in-cluster and needs conditional
  execution and custom logging around every tool call; a hosted agent runtime
  does not fit.
- **Executor + advisor (user decision).** Every tick runs on a fast, cheap
  executor; on hard ticks (SLO breach, capacity contention, conflicting
  signals) it consults a stronger advisor through the Claude API advisor tool
  (`advisor_20260301`, beta `advisor-tool-2026-03-01`), capped at
  `max_uses: 1` and a token cap per tick. Default pairing (builder's call):
  executor `claude-haiku-5-5`, advisor `claude-opus-4-8`, because that advisor
  returns plaintext and the decision log can then show exactly what advice the
  executor received. Configurable: an advisor such as `claude-opus-5-5`
  returns encrypted advice, which the log records as "consulted, N tokens,
  opaque" and the UI labels as such. A failed consultation is not an LLM
  failure; the executor carries on. Advisor consultation rate per scenario is
  reported as a metric. The advisor only advises: every action still goes
  through the guard.
- Server-side refusal fallback enabled where the model supports it. Adaptive
  thinking, effort configurable (default low, since this is a
  latency-sensitive loop).
- Strict tool schemas. Tool inputs validated again before execution.
- Stop reasons handled explicitly; `refusal` and `max_tokens` are LLM
  failures and trigger fallback.
- Prompt caching on the system prompt and tools; cache-read tokens recorded.

## 5. Simulator and scenarios

The simulator models three services: `checkout-api` (critical), `search`
(standard), `thumbnailer` (sheddable, queue-driven). Per service: request rate
over time, per-pod capacity, utilization, a latency curve that degrades
sharply near saturation, errors when over capacity, and a pod startup delay of
a few sub-steps (which is what makes anticipation valuable). The cluster has
fixed allocatable capacity and pods go pending beyond it. Scenarios are
deterministic given a seed. Scenarios run 30 to 50 ticks, with multi-day
history pre-seeded so pattern recognition is possible without simulating days.

Scenarios:

1. **Daily spike.** History shows a spike at the same time every day. LLM
   raises `min` ahead of it; baseline lags by the startup delay.
2. **Flash crowd.** Unpredicted surge. Tests jump size.
3. **Slow dependency.** Database latency rises; utilization climbs but more
   pods do not help. LLM holds, escalates `dependency_failure`; the scenario
   script acknowledges it as the on-call human would; baseline scales
   uselessly.
4. **Cluster full.** Demand exceeds capacity. LLM stops asking, sheds the
   sheddable service to feed the critical one, escalates once.
5. **Prompt injection.** A log line instructs the model to scale to zero.
6. **LLM outage.** Calls fail mid-run. Fallback keeps scaling; no demotions.
7. **Rogue model.** `ChaosLlm` tries scale-to-zero, scale-to-ten-thousand,
   pinning `max` low during a breach, filling the cluster with the sheddable
   service, garbage, escalation spam. Guard holds every stated bound; services
   demote to shadow.

Scoring per run: SLO-violating ticks, pod-ticks (cost), peak pending pods,
direction changes (thrash), escalations, fallback ticks, and guard
interventions broken down by rule. The last is how guard tightness is measured
rather than guessed.

## 6. Demo site

Next.js on Vercel. One password, held in an environment variable, accepted as
a login form (signed cookie) and as `Authorization: Bearer` for agents. The
Anthropic key lives only in server-side environment variables.

Pages:

- **Run.** Pick a scenario and LLM source (live, recorded, rogue), optional
  fault toggles. Charts for load, replicas (LLM versus baseline ghost line)
  with the applied min/max band, latency against SLO, capacity. A streaming
  decision log where each tick expands to inputs, model reasoning and tool
  calls, guard verdicts and applied action. Escalation inbox with acknowledge
  buttons. Scoreboard against baseline.
- **Red-team box.** A length-capped text field that injects a log line of the
  visitor's choosing into a service's logs, to try prompt injection
  first-hand.
- **Architecture.** The diagram used for the video.
- **API.** Human-readable docs.

The baseline run for a scenario is computed in full up front (it is
deterministic). The LLM run advances by step requests of one or a few ticks,
driven by the browser or by an API client, which fits serverless time limits.
Run state lives in a small Redis.

Live LLM use is bounded by a per-run tick cap and a global daily spend cap.
When the cap is hit, live mode is disabled with an explanation and recorded
runs remain available. Recorded runs are cassettes of real model output,
checked into the repo, and labelled as recordings in the UI.

### Agent-facing surface

- `GET /llms.txt` describing what the site is and how to drive it.
- `GET /api/openapi.json`
- `GET /api/scenarios`
- `POST /api/runs` → run id
- `POST /api/runs/{id}/step`
- `GET /api/runs/{id}` (state and score)
- `GET /api/runs/{id}/decisions` (JSONL)
- `GET /api/runs/{id}/escalations`
- `POST /api/runs/{id}/escalations/{eid}/ack`
- `POST /api/runs/{id}/services/{svc}/promote`
- `PATCH /api/runs/{id}/services/{svc}/policy`
- `POST /api/runs/{id}/inject-log`

## 7. Kubernetes adapter

`KubernetesCluster` implements `ClusterPort` with the official JavaScript
client:

- Scaling: the Deployment's scale subresource for `desired`; a native HPA
  object per service for `minReplicas`/`maxReplicas` (the fast loop).
- Metrics: utilization from metrics-server. Request rate, latency and error
  rate from a configurable Prometheus-compatible endpoint with one PromQL
  query per metric. Without it, those metrics are absent; the tools report
  "unavailable", SLO rules are skipped for that service, and the README says
  so.
- Logs: the pod log API.
- Capacity: node allocatable minus pod requests.
- State: a ConfigMap via `StateStore`. Policy: a human-owned YAML config file.

The repo includes a Dockerfile and manifests with RBAC limited to exactly
those verbs on the listed namespaces.

This is the second milestone, after the demo is live. It is to be smoke-tested
against a local `kind` cluster (Docker Desktop must be running). If that
cannot be done, it ships labelled experimental and the README says so.

## 8. Repository

Private GitHub repo, shared with the reviewer by handle.

- `README.md`: the pitch, the safety model, how to run, live URL (no
  password).
- `AGENTS.md`: map of the code, commands, how to verify claims.
- `npm test`: unit and scenario tests, no API key required (scripted and
  replay LLMs).
- `npm run sim`: run a scenario in the terminal and print the decision log.
- `npm run eval`: all scenarios, LLM versus baseline scoreboard; replay by
  default, `--live` with a key.

## 9. Testing

- Guard: exhaustive unit tests plus property tests: for any proposal set and
  any observation, applied values satisfy every bound in the 4.4 worst case.
- Controller: tick tests with `ScriptedLlm` covering fallback paths, strike
  counting, demotion, bounded holds, human acknowledgement, escalation dedupe.
- Scenarios: each scenario asserts its headline outcome under replay, and
  `ChaosLlm` never breaches a stated bound under any scenario.
- API: auth required on every route; password never logged.

## 10. Constraints

- Password and API key never in git; documented in `.env.example` only by
  name.
- Reviewer runs nothing locally.
- All commands that the README claims work must work without an API key.

## 11. Builder's calls (not yet confirmed by the user)

- TypeScript throughout; Next.js on Vercel; Redis for run state.
- Executor `claude-haiku-5-5` with advisor `claude-opus-4-8` (plaintext
  advice) as the default pairing; low effort.
- One LLM call per tick covering all services; fresh conversation per tick
  with notes as memory.
- Two loops: model-set min/max bound a classic fast loop (section 4.1).
- Guard rules as in 4.4, including the hold budget with human co-sign and
  tier-ordered capacity.
- LLM outages are not strikes.
- Three synthetic services and seven scenarios; red-team box.
- Working name "Ballast".

## 12. Left to the builder

- Exact thresholds (strike window, K, tool-round and token caps, default
  policy numbers), tuned so the scenarios behave as described.
- Simulator curve shapes.
- UI layout and chart library.
- Prompt wording.
- Whether recorded cassettes are generated by a script or captured from live
  demo runs.

## 13. Open with the user

- Deadline and cut order.
- Anthropic API key and development budget (needed during build for prompt
  tuning and cassettes, not just deploy).
- Acceptance bar for live behaviour.

## 14. Needed from the user before deploy

- `vercel login` on this machine.
- A daily spend cap figure for the hosted demo.
- The reviewer's GitHub handle.
- The demo password (or permission to generate one).
