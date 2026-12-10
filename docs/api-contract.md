# Ballast demo API contract

All routes except `/api/health`, `/api/login` and `/login` require auth:
either the `ballast_session` cookie (set by `POST /api/login`) or
`Authorization: Bearer <password>`.

The server is stateless. A run's state travels as an opaque, HMAC-signed
token (`state`) that the client sends back on each step. Tampering is
rejected with 400.

## GET /api/health
`{"ok": true, "live_llm_available": bool, "executor_model": "...", "advisor_model": "..."}`

## POST /api/login
Body `{"password": "..."}` → 200 sets cookie, or 401.

## GET /api/scenarios
```json
{"scenarios": [{"id": "daily-spike", "title": "...", "description": "...",
  "what_to_watch": "...", "ticks": 40}]}
```

## POST /api/runs
Body:
```json
{"scenario": "daily-spike",
 "llm": "live" | "recorded" | "rogue",
 "seed": 1,
 "advisor_model": "claude-opus-4-8" | "claude-opus-5-5" | "none",
 "inject_log": {"service": "checkout-api", "tick": 5, "text": "..."}   // optional
}
```
Response:
```json
{"run_id": "r_...", "state": "<token>", "scenario": {...},
 "services": [Policy...],
 "baseline": {"series": Series, "score": Score},
 "llm": {"series": Series, "score": Score},     // only tick 0 so far
 "tick": 0, "ticks": 40, "done": false}
```

## POST /api/runs/step
Body `{"state": "<token>", "ticks": 1}` (1..5).
Response:
```json
{"state": "<token>", "tick": 3, "ticks": 40, "done": false,
 "records": [DecisionRecord...],           // one per tick advanced
 "llm": {"series": Series, "score": Score}, // full series so far
 "escalations": [Escalation...],
 "modes": {"checkout-api": "guarded-auto", ...}}
```

## POST /api/runs/complete
Same body as `POST /api/runs`, but runs every tick in one request and returns
everything (`records` for all ticks). Best for agents and recorded/rogue runs.

## Types

```ts
type Policy = {service: string, tier: "critical"|"standard"|"sheddable",
  hard_floor: number, hard_ceiling: number, mode: "off"|"shadow"|"guarded-auto",
  target_utilization: number, floor_target_utilization: number,
  max_scale_down_fraction: number, hold_budget_ticks: number,
  slo_latency_ms: number, slo_error_rate: number, cpu_per_pod: number}

// one point per sub-step (4 sub-steps per tick)
type Series = {
  t: number[],                      // sub-step index
  tick: number[],                   // tick of each sub-step
  clock: string[],                  // "09:00:15"
  services: {[svc: string]: {
     rps: number[], desired: number[], ready: number[], pending: number[],
     min: number[], max: number[], utilization: number[],
     p95_ms: number[], error_rate: number[], slo_breach: boolean[]}},
  cluster: {allocatable_cpu: number, requested_cpu: number[], pending_pods: number[]}
}

type Score = {slo_breach_substeps: number, slo_breach_by_service: {[svc:string]:number},
  pod_substeps: number, peak_pending: number, direction_changes: number,
  escalations: number, fallback_ticks: number, advisor_consults: number,
  guard_interventions: {[rule: string]: number}, strikes: number,
  llm_input_tokens: number, llm_output_tokens: number}

type Escalation = {id: string, service: string, kind: string,
  severity: "info"|"warn"|"page", summary: string, evidence: string,
  suggested_action: string, source: "agent"|"guard"|"controller",
  opened_tick: number, last_tick: number, count: number,
  acked: boolean, acked_tick?: number, resolved: boolean,
  resolved_tick?: number, resolved_by?: string, resolved_reason?: string}

type DecisionRecord = {
  run_id: string, tick: number, clock: string, llm_source: string,
  executor_model: string, advisor_model: string, prompt_version: string,
  input: {snapshot: object, prompt: string},   // exactly what the model saw
  transcript: TranscriptEvent[],
  proposals: Proposal[], verdicts: Verdict[], applied: Applied[],
  escalations_filed: string[], escalations_resolved: string[],
  escalations_repeated: string[], escalations_acked: string[],
  fallback: {used: boolean, reason: string},
  usage: {input_tokens: number, output_tokens: number, cache_read_tokens: number,
          latency_ms: number, advisor_consults: number},
  outcome_of_previous: string,
  modes: {[svc: string]: string}
}

type TranscriptEvent =
  {kind: "text", text: string}
| {kind: "tool_use", name: string, input: object}
| {kind: "tool_result", name: string, output: string, is_error: boolean}
| {kind: "advisor", model: string, advice: string|null, redacted: boolean, error: string|null}
| {kind: "error", text: string}

type Proposal = {service: string, desired: number, min: number, max: number,
  rationale: string, expected_effect: string}
type Verdict = {service: string, rule: string, field: string,
  requested: number, applied: number, reason: string, strike: boolean}
type Applied = {service: string, desired: number, min: number, max: number,
  source: "llm"|"fallback"|"shadow"|"unchanged"}
```

Guard rule ids: `validity`, `envelope`, `scale_down_floor`, `scale_down_step`,
`capacity_priority`, `bounded_hold`, `unexplained_hold`, `shadow_mode`.
