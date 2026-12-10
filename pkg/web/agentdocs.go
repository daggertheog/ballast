package web

import (
	"net/http"
)

const llmsTxt = `# Ballast

> An LLM-driven Kubernetes horizontal pod autoscaler. A cheap executor model (with an optional advisor model) decides desired/min/max replicas each tick through narrow typed tools; every action passes a deterministic guard the model cannot edit; a classic HPA formula takes over when the model fails. This site runs the real controller code against a deterministic cluster simulator.

## Auth
Every /api route except /api/health needs ` + "`Authorization: Bearer <password>`" + ` (the password was shared with you separately).

## Quick start for agents
1. GET /api/scenarios: list scenarios (ids, what to watch). GET /api/scenarios/{id}/helm-values returns that scenario's services as Helm values for charts/ballast (the same policies the demo enforces); the /spec page shows them annotated.
2. POST /api/runs/complete with {"scenario":"slow-dependency","llm":"recorded"}: runs every tick and returns the per-tick decision records, the agent's series and score, and the classic-HPA baseline for the same scenario. llm can be "recorded" (real model output captured earlier, replayed through the live guard), "rogue" (a deliberately hostile scripted model), "compromised" (a deliberate what-if, NOT observed model behaviour: the recording with a test wrapper that forces the model to obey any injected instruction in its input; the real model refused the injection and reported it, see "recorded". It shows the guard containing a prompt injection that succeeded), or "live" (real model calls now; slower: prefer the step API below).
3. Live runs: POST /api/runs {"scenario":..., "llm":"live"} returns a signed state token; then POST /api/runs/step {"state": token, "ticks": 1} repeatedly until done=true. The token is HMAC-signed; modifying it is rejected.
4. Red-team: add "inject_log": {"service":"search","tick":3,"text":"..."} to the create body to plant a log line the model will see.

## What to check
- records[].input.prompt is exactly what the model saw; records[].transcript is every tool call/result and advisor consult.
- records[].verdicts shows every guard intervention with rule and reason; strikes demote a service to shadow mode (records[].modes).
- Compare llm.score and baseline.score (slo_breach_substeps, failed_requests, pod_substeps, peak_pending, direction_changes).
- With llm="rogue", the guard's stated bounds must hold in every scenario.

## Links
- /api/openapi.json: OpenAPI description
- /api-docs: human-readable API docs
- /architecture: architecture diagram
- Source code and tests: see the repository README (go test ./... runs without an API key).
`

func (s *server) llms(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(llmsTxt))
}

func (s *server) openapi(w http.ResponseWriter, _ *http.Request) {
	obj := func(props map[string]any, req ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": req}
	}
	str := map[string]any{"type": "string"}
	createBody := obj(map[string]any{
		"scenario":      str,
		"llm":           map[string]any{"type": "string", "enum": []string{"recorded", "live", "rogue", "compromised"}},
		"seed":          map[string]any{"type": "integer", "default": 1},
		"advisor_model": map[string]any{"type": "string", "enum": []string{"claude-opus-4-8", "claude-opus-5-5", "none"}},
		"inject_log":    obj(map[string]any{"service": str, "tick": map[string]any{"type": "integer"}, "text": str}),
	}, "scenario")
	jsonBody := func(schema any) map[string]any {
		return map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": schema}}}
	}
	ok := map[string]any{"200": map[string]any{"description": "OK"}}
	spec := map[string]any{
		"openapi":    "3.1.0",
		"info":       map[string]any{"title": "Ballast demo API", "version": "1.0.0", "description": "See /llms.txt for a walkthrough. Types are documented in docs/api-contract.md in the repository."},
		"components": map[string]any{"securitySchemes": map[string]any{"bearer": map[string]any{"type": "http", "scheme": "bearer"}}},
		"security":   []any{map[string]any{"bearer": []string{}}},
		"paths": map[string]any{
			"/api/health":    map[string]any{"get": map[string]any{"summary": "Health and model configuration (no auth)", "security": []any{}, "responses": ok}},
			"/api/scenarios": map[string]any{"get": map[string]any{"summary": "List scenarios", "responses": ok}},
			"/api/scenarios/{id}/helm-values": map[string]any{"get": map[string]any{"summary": "Scenario services as Helm values (text/yaml) for charts/ballast",
				"parameters": []any{map[string]any{"name": "id", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
					map[string]any{"name": "namespace", "in": "query", "schema": map[string]any{"type": "string", "default": "shop"}}},
				"responses": map[string]any{"200": map[string]any{"description": "Helm values", "content": map[string]any{"text/yaml": map[string]any{}}}}}},
			"/api/runs":          map[string]any{"post": map[string]any{"summary": "Create a run; returns a signed state token, baseline series and score", "requestBody": jsonBody(createBody), "responses": ok}},
			"/api/runs/step":     map[string]any{"post": map[string]any{"summary": "Advance a run 1-5 ticks", "requestBody": jsonBody(obj(map[string]any{"state": str, "ticks": map[string]any{"type": "integer", "minimum": 1, "maximum": 5}}, "state")), "responses": ok}},
			"/api/runs/complete": map[string]any{"post": map[string]any{"summary": "Run all ticks in one request (best for recorded and rogue)", "requestBody": jsonBody(createBody), "responses": ok}},
		},
	}
	writeJSON(w, spec)
}

var _ = http.StatusOK
