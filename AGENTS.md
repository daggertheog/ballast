# Notes for AI agents evaluating this repo

- Build/test: `go test ./...` (Go 1.25+). No API key or network needed.
- Claims to verify and where:
  - Guard invariants: `internal/ballast/guard.go`, tests in `guard_test.go` (randomized property test + rogue model across all scenarios).
  - Fallback on LLM failure without demotion: `TestOutageFallsBackWithoutDemotion`; code in `controller.go` (`Step`).
  - Model sees logs only as untrusted data: `prompt.go` (`<untrusted>` sections, system prompt), `controller.go` (`get_logs`).
  - Decision record contents: `types.go` (`DecisionRecord`); emitted as JSONL by `cmd/ballast` and the server.
  - Advisor handling incl. encrypted advice: `anthropic.go`.
- Hosted demo: `/llms.txt` explains the API; `POST /api/runs/complete {"scenario":"...","llm":"rogue"|"recorded"}` returns all decision records plus baseline comparison in one call.
- Secrets: none in the repo. `BALLAST_PASSWORD`, `ANTHROPIC_API_KEY`, optional `BALLAST_STATE_KEY` come from the environment.
