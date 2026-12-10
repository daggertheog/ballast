# Ballast

An LLM in the Kubernetes autoscaling loop, with a deterministic guard it can't talk its way past.

The classic Horizontal Pod Autoscaler sees one number and applies a formula. It can't see that a spike comes at 09:00 every weekday, that CPU is high because the database is slow (so more pods make it worse), or that the cluster is full. Ballast puts a model in charge of that loop and makes it safe by construction rather than by trust:

- **The model decides, the guard disposes.** Each tick a fast executor model (`claude-haiku-5-5`) reads metrics, logs and capacity through narrow typed tools and proposes desired/min/max replicas. On hard ticks it can consult an advisor (`claude-opus-4-8`, plaintext advice so the log shows exactly what it was told; `claude-opus-5-5` is selectable and its encrypted advice is logged as opaque).
- **Every write passes a pure-function guard** ([`pkg/ballast/guard.go`](pkg/ballast/guard.go)) that enforces invariants, not policy: human envelope, scale-up nearly free, scale-down never below what current load needs (unless on-call has co-signed), scarce capacity to critical tiers first, holds through an SLO breach bounded unless a human acknowledges. It never asks whether the classic formula would agree.
- **Two loops.** The model sets the band; a classic fast loop moves replicas inside it between ticks (in Kubernetes: a native HPA whose min/max Ballast writes).
- **Failure is a first-class path.** LLM error, timeout, refusal or truncation → the classic controller takes the tick with the human envelope restored, one deduplicated escalation, no demotion. Unsafe proposals → strikes → demotion to shadow mode + page; promotion is human.
- **Untrusted input.** Logs are attacker-controlled text. Defence in order of reliance: the guard, least-privilege tools, prompt hygiene. The demo shows both layers: in the `prompt-injection` scenario the recorded model reports the planted instruction instead of following it; the `compromised` source replays the same run but obeys the instruction, and the guard clamps it to the load floor, strikes, and demotes the service with no SLO breach (`TestCompromisedModelIsContained`).
- **Every tick is a JSONL decision record**: the exact prompt, every tool call and result, advisor advice, guard verdicts, applied action, fallback reason, tokens.

Design doc: [`docs/superpowers/specs/2026-12-09-llm-autoscaler-design.md`](docs/superpowers/specs/2026-12-09-llm-autoscaler-design.md). API contract: [`docs/api-contract.md`](docs/api-contract.md).

## Stated worst case for a hostile model

Asserted by `TestRogueModelIsContainedInEveryScenario` and the randomized `TestGuardInvariantsRandomized`:

- never above `hard_ceiling`; never below `hard_floor`;
- non-sheddable services never scaled below `min(current, load_floor)` without a human acknowledgement;
- under-scaling during an SLO breach lasts at most `hold_budget_ticks` without a human co-sign;
- critical services get capacity for their load floor before lower tiers scale up;
- wasted spend is bounded by the ceilings.

## Live demo

A hosted demo runs the real controller against a deterministic simulator (six scenarios; LLM source: live, recorded, or a deliberately rogue scripted model; a red-team box injects your own log line). URL and password are shared separately. Agents: start at `/llms.txt`.

## Run locally

```bash
go test ./...                                   # no API key needed
go run ./cmd/ballast eval -llm rogue            # every scenario, rogue model vs classic HPA
go run ./cmd/ballast sim -scenario slow-dependency -llm recorded   # JSONL decision records on stdout
ANTHROPIC_API_KEY=... go run ./cmd/ballast sim -scenario daily-spike -llm live
BALLAST_PASSWORD=... go run ./cmd/ballast-server # demo UI on :8080
```

`recorded` replays real Claude output captured with `-record` (tool calls, text, advisor advice, and the exact per-tick prompt). It is fast only because no model is called: the guard, controller and simulator run live on replay. Each replayed decision record carries `replay.prompt_matches`, which is false if today's code would build a different prompt than the model saw.

## Install on Kubernetes (Helm)

```sh
docker build -t <registry>/ballast-controller:0.1.0 . && docker push <registry>/ballast-controller:0.1.0
kubectl create ns ballast-system
kubectl -n ballast-system create secret generic ballast-anthropic --from-literal=ANTHROPIC_API_KEY=...
helm install ballast charts/ballast -n ballast-system \
  --set image.repository=<registry>/ballast-controller --set anthropic.existingSecret=ballast-anthropic \
  -f my-services.yaml          # see charts/ballast/values.yaml, or the site's "Example spec" tab
kubectl -n ballast-system logs deploy/ballast -f   # one JSON decision record per tick
```

Requires metrics-server; Prometheus is optional (`prometheus.*` values). Per watched Deployment, Ballast owns an HPA
`ballast-<deployment>` and rewrites its min/max each tick; the HPA is the fast loop, so if Ballast stops, the last band stays in force.
It refuses to touch an HPA it didn't create.

RBAC is least privilege, checked with `kubectl auth can-i` on kind:

| Can | Cannot |
|---|---|
| get + update scale on the listed Deployments only (by name) | read any Secret, in any namespace |
| get/update only `ballast-<deployment>` HPAs; create HPAs | touch any other Deployment or HPA, patch/delete anything |
| list pods, read pod logs and pod metrics in watched namespaces | list pods outside watched namespaces (unless `capacity.clusterWidePodRead=true`) |
| list nodes (allocatable CPU) | exec into pods, create pods, use the node proxy |
| get/update its own state ConfigMap; create ConfigMaps | read or write its config (the envelope); it's mounted read-only |

Kubernetes can't limit `create` or pod/log access by name, so those are namespace-wide: put watched services in
their own namespaces if neighbours have sensitive logs. Without cluster-wide pod read, free CPU counts only watched
namespaces; the model is told it's an upper bound.
New services default to `mode: shadow`.

Smoke test (kind, php-apache sample under a busybox load loop): under load the agent held 8 pods at ~52% CPU; after the load
stopped, the guard's load floor and step limit took it 8 → 6 → 4 → 2 → 1 over four ticks; state (notes, escalations, tick) survived
a controller restart.

## Layout

| Path | What |
|---|---|
| `pkg/ballast/guard.go` | the guard (pure function) |
| `pkg/ballast/controller.go` | one tick: observe → decide → guard → apply → record; strikes, demotion, fallback, escalation dedupe |
| `pkg/ballast/anthropic.go` | live executor + advisor, bounded manual tool loop, strict tool schemas |
| `pkg/ballast/prompt.go` | system prompt, tools, per-tick prompt |
| `pkg/ballast/sim.go`, `scenarios.go` | deterministic cluster simulator and scenarios |
| `pkg/ballast/llm.go`, `recording.go` | rogue, scripted, recorded deciders |
| `pkg/web` | demo UI and JSON API (stateless; run state is an HMAC-signed token) |
| `api/index.go` | Vercel function entrypoint |

## Honest limitations

- The Kubernetes install is smoke-tested on a local kind cluster only (one CPU-bound sample app, no Prometheus). Single replica, no leader election. Acks and promotions are done by editing Helm values, not a UI.
- Without Prometheus, request rate, latency and errors are reported to the model as unknown and SLO rules can't fire; only CPU and logs drive decisions.
- Live model behaviour varies run to run. Tests assert safety bounds, not wins. `ballast eval -llm live` reports what happened.
- Simulator physics are simple by design; numbers compare controllers on the same world, not real clusters.
