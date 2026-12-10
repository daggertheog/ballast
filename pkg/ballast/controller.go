package ballast

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	strikeWindowTicks  = 10
	strikesToDemote    = 3
	recentDecisionsK   = 5
	notesMaxChars      = 600
	maxEscalationsTick = 5
)

// Series is per-sub-step telemetry for charts.
type Series struct {
	T        []int                     `json:"t"`
	Tick     []int                     `json:"tick"`
	Clock    []string                  `json:"clock"`
	Services map[string]*ServiceSeries `json:"services"`
	Cluster  ClusterSeries             `json:"cluster"`
}

type ServiceSeries struct {
	RPS         []float64 `json:"rps"`
	Desired     []int     `json:"desired"`
	Ready       []int     `json:"ready"`
	Pending     []int     `json:"pending"`
	Min         []int     `json:"min"`
	Max         []int     `json:"max"`
	Utilization []float64 `json:"utilization"`
	P95Ms       []float64 `json:"p95_ms"`
	ErrorRate   []float64 `json:"error_rate"`
	SLOBreach   []bool    `json:"slo_breach"`
}

type ClusterSeries struct {
	AllocatableCPU float64   `json:"allocatable_cpu"`
	RequestedCPU   []float64 `json:"requested_cpu"`
	PendingPods    []int     `json:"pending_pods"`
}

// Score summarizes a run.
type Score struct {
	SLOBreachSubsteps  int            `json:"slo_breach_substeps"`
	SLOBreachByService map[string]int `json:"slo_breach_by_service"`
	FailedRequests     int            `json:"failed_requests"`
	PodSubsteps        int            `json:"pod_substeps"`
	PeakPending        int            `json:"peak_pending"`
	DirectionChanges   int            `json:"direction_changes"`
	Escalations        int            `json:"escalations"`
	FallbackTicks      int            `json:"fallback_ticks"`
	AdvisorConsults    int            `json:"advisor_consults"`
	GuardInterventions map[string]int `json:"guard_interventions"`
	Strikes            int            `json:"strikes"`
	LLMInputTokens     int64          `json:"llm_input_tokens"`
	LLMOutputTokens    int64          `json:"llm_output_tokens"`
}

// Run is the full, serializable state of one controller run against the simulator.
type Run struct {
	ID            string            `json:"id"`
	LLMSource     string            `json:"llm_source"`
	ExecutorModel string            `json:"executor_model"`
	AdvisorModel  string            `json:"advisor_model"`
	Sim           *Sim              `json:"sim"`
	Modes         map[string]Mode   `json:"modes"`
	Notes         map[string]string `json:"notes"`
	Strikes       map[string][]int  `json:"strikes"`
	HoldTicks     map[string]int    `json:"hold_ticks"`
	Escalations   []Escalation      `json:"escalations"`
	Recent        []string          `json:"recent"`
	Expected      map[string]string `json:"expected"`
	Series        *Series           `json:"series"`
	Score         Score             `json:"score"`
	NextEsc       int               `json:"next_esc"`
	LastDir       map[string]int    `json:"last_dir"`
	// Baseline marks a pure classic-HPA comparison run (no slow loop at all).
	Baseline bool `json:"baseline"`
	// Tick counts control ticks when there is no simulator (real clusters).
	TickN int `json:"tick_n"`

	cluster Cluster
}

// NewClusterRun creates a controller for a real cluster.
func NewClusterRun(id string, c Cluster, executor, advisor string) *Run {
	r := &Run{ID: id, LLMSource: "live", ExecutorModel: executor, AdvisorModel: advisor, cluster: c,
		Modes: map[string]Mode{}, Notes: map[string]string{}, Strikes: map[string][]int{}, HoldTicks: map[string]int{},
		Expected: map[string]string{}, LastDir: map[string]int{},
		Score: Score{SLOBreachByService: map[string]int{}, GuardInterventions: map[string]int{}}}
	r.SyncModes()
	return r
}

// SetCluster attaches a cluster after the run was restored from saved state.
func (r *Run) SetCluster(c Cluster) { r.cluster = c; r.SyncModes() }

// SyncModes adds modes for newly configured services and applies human mode changes:
// a human may set off or shadow at any time; guarded-auto is only granted while the
// controller has not demoted the service (promotion = clearing its state).
func (r *Run) SyncModes() {
	for _, p := range r.Policies() {
		cur, ok := r.Modes[p.Service]
		if !ok || p.Mode != ModeGuardedAuto || cur != ModeShadow {
			r.Modes[p.Service] = p.Mode
		}
	}
}

// serviceNames is the tool enum: the configured services in a real cluster, the
// fixed demo set in the simulator (keeps recorded prompts byte-identical).
func (r *Run) serviceNames() []string {
	if r.Sim != nil {
		return nil
	}
	var out []string
	for _, p := range r.Policies() {
		out = append(out, p.Service)
	}
	return out
}

func (r *Run) cl() Cluster {
	if r.cluster != nil {
		return r.cluster
	}
	return simCluster{r.Sim}
}

func (r *Run) tick() int {
	if r.Sim != nil {
		return r.Sim.Tick()
	}
	return r.TickN
}

// NewRun creates a run for a scenario.
func NewRun(id string, sc *Scenario, seed int64, llmSource, executor, advisor string, baseline bool) *Run {
	r := &Run{ID: id, LLMSource: llmSource, ExecutorModel: executor, AdvisorModel: advisor, Sim: NewSim(sc, seed),
		Modes: map[string]Mode{}, Notes: map[string]string{}, Strikes: map[string][]int{}, HoldTicks: map[string]int{},
		Expected: map[string]string{}, LastDir: map[string]int{}, Baseline: baseline,
		Series: &Series{Services: map[string]*ServiceSeries{}, Cluster: ClusterSeries{AllocatableCPU: sc.AllocatableCPU}},
		Score:  Score{SLOBreachByService: map[string]int{}, GuardInterventions: map[string]int{}}}
	for _, p := range sc.Policies {
		r.Modes[p.Service] = p.Mode
	}
	r.record()
	return r
}

// Attach re-links a deserialized run to its scenario.
func (r *Run) Attach() error {
	sc, ok := GetScenario(r.Sim.ScenarioID)
	if !ok {
		return fmt.Errorf("unknown scenario %q", r.Sim.ScenarioID)
	}
	r.Sim.Attach(sc)
	return nil
}

// Policies returns the human-owned policies.
func (r *Run) Policies() []Policy { return r.cl().Policies() }

func (r *Run) policy(name string) (Policy, bool) {
	for _, p := range r.Policies() {
		if p.Service == name {
			return p, true
		}
	}
	return Policy{}, false
}

// Done reports whether the scenario has finished.
func (r *Run) Done() bool { n := r.cl().TotalTicks(); return n > 0 && r.tick() >= n }

// RunBaseline runs the pure classic HPA for the whole scenario.
func RunBaseline(sc *Scenario, seed int64) *Run {
	r := NewRun("baseline", sc, seed, "none", "", "", true)
	for !r.Done() {
		for i := 0; i < SubstepsPerTick; i++ {
			r.Sim.Advance(true)
			r.record()
		}
	}
	return r
}

// Step runs one control tick: observe, decide, guard, apply, advance, record.
func (r *Run) Step(ctx context.Context, d Decider) DecisionRecord {
	cl := r.cl()
	obs := cl.Observe()
	obs.Tick = r.tick()
	tick := obs.Tick
	advisorOn := r.AdvisorModel != "" && r.AdvisorModel != "none"
	rec := DecisionRecord{RunID: r.ID, Tick: tick, Clock: obs.Clock, LLMSource: d.Name(), ExecutorModel: r.ExecutorModel,
		AdvisorModel: r.AdvisorModel, PromptVersion: PromptVersion(advisorOn, r.serviceNames()...), Modes: map[string]Mode{},
		Transcript: []TranscriptEvent{}, Proposals: []Proposal{}, Verdicts: []Verdict{}, Applied: []Applied{},
		EscalationsFiled: []string{}, EscalationsResolved: []string{},
		EscalationsRepeated: []string{}, EscalationsAcked: []string{}}

	// Simulated on-call acknowledgements.
	for i := range r.Escalations {
		e := &r.Escalations[i]
		if !e.Resolved && !e.Acked && cl.Acknowledged(*e, tick) {
			e.Acked, e.AckedTick = true, tick
			rec.EscalationsAcked = append(rec.EscalationsAcked, e.ID)
		}
	}

	rec.OutcomeOfPrevious = r.outcomeOfPrevious(obs)
	system := SystemPrompt
	if advisorOn {
		system += AdvisorAddendum
	}
	prompt := r.BuildPrompt(obs)
	rec.Input = DecisionInput{Snapshot: obs, Prompt: prompt}
	rec.Injections = cl.Injections(tick)
	if rec.Injections == nil {
		rec.Injections = []string{}
	}

	exec := &tickExec{run: r, obs: obs, rec: &rec}
	var err error
	if cl.LLMDown(tick) && !r.isRogue(d) {
		err = fmt.Errorf("LLM API unavailable (simulated outage)")
	} else {
		cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		start := time.Now()
		var res DecideResult
		res, err = d.Decide(cctx, DecideRequest{Tick: tick, System: system, Prompt: prompt, Tools: Tools(r.serviceNames()...), Injections: rec.Injections}, exec)
		cancel()
		rec.Transcript = append(rec.Transcript, res.Transcript...)
		rec.Usage = res.Usage
		if rec.Usage.LatencyMs == 0 {
			rec.Usage.LatencyMs = time.Since(start).Milliseconds()
		}
	}

	var applied []Applied
	if err != nil {
		rec.Transcript = append(rec.Transcript, TranscriptEvent{Kind: "error", Text: err.Error()})
		rec.Fallback = Fallback{Used: true, Reason: err.Error()}
		r.Score.FallbackTicks++
		// Classic controller takes the tick: human envelope restored, fast loop decides.
		for _, p := range r.Policies() {
			s, _ := obs.Svc(p.Service)
			if r.Modes[p.Service] == ModeOff {
				continue
			}
			applied = append(applied, Applied{Service: p.Service, Desired: s.Desired, Min: p.HardFloor, Max: p.HardCeiling, Source: "fallback"})
		}
		r.fileEscalation(&rec, Escalation{Kind: "llm_unavailable", Severity: "warn", Source: "controller",
			Summary: "LLM decisions failing; classic controller is scaling within the human envelope", Evidence: err.Error(),
			SuggestedAction: "Check LLM provider status and spend limits"}, tick)
	} else {
		rec.Proposals = exec.proposals
		out := r.guard(obs, exec.proposals)
		rec.Verdicts = append(rec.Verdicts, out.Verdicts...)
		for _, e := range out.Escalations {
			r.fileEscalation(&rec, e, tick)
		}
		r.HoldTicks = out.HoldTicks
		applied = out.Applied
		// Shadow services: record what the model wanted, apply the envelope instead.
		for i, a := range applied {
			if r.Modes[a.Service] == ModeShadow {
				p, _ := r.policy(a.Service)
				s, _ := obs.Svc(a.Service)
				if a.Source == "llm" {
					rec.Verdicts = append(rec.Verdicts, Verdict{Service: a.Service, Rule: RuleShadow, Field: "all", Requested: a.Desired, Applied: s.Desired,
						Reason: "service is in shadow mode: proposal recorded, classic controller applied"})
				}
				applied[i] = Applied{Service: a.Service, Desired: s.Desired, Min: p.HardFloor, Max: p.HardCeiling, Source: "shadow"}
			}
		}
		for _, p := range exec.proposals {
			r.Expected[p.Service] = p.ExpectedEffect
		}
	}

	// Strikes and demotion.
	struck := map[string]bool{}
	for _, v := range rec.Verdicts {
		r.Score.GuardInterventions[v.Rule]++
		if v.Strike && !struck[v.Service] { // at most one strike per service per tick
			struck[v.Service] = true
			r.Score.Strikes++
			r.Strikes[v.Service] = append(r.Strikes[v.Service], tick)
		}
	}
	for svc, ticks := range r.Strikes {
		var keep []int
		for _, t := range ticks {
			if tick-t < strikeWindowTicks {
				keep = append(keep, t)
			}
		}
		r.Strikes[svc] = keep
		if len(keep) >= strikesToDemote && r.Modes[svc] == ModeGuardedAuto {
			r.Modes[svc] = ModeShadow
			p, _ := r.policy(svc)
			s, _ := obs.Svc(svc)
			for i, a := range applied {
				if a.Service == svc {
					applied[i] = Applied{Service: svc, Desired: maxInt(a.Desired, s.Desired), Min: p.HardFloor, Max: p.HardCeiling, Source: "shadow"}
				}
			}
			r.fileEscalation(&rec, Escalation{Service: svc, Kind: "demoted_to_shadow", Severity: "page", Source: "controller",
				Summary:  fmt.Sprintf("%s demoted from guarded-auto to shadow after %d strikes in %d ticks", svc, len(keep), strikeWindowTicks),
				Evidence: fmt.Sprintf("strike ticks %v", keep), SuggestedAction: "Review the decision log; promote back manually when satisfied"}, tick)
		}
	}

	// Apply.
	for _, a := range applied {
		if err := cl.SetScaling(a.Service, a.Desired, a.Min, a.Max); err != nil {
			rec.Transcript = append(rec.Transcript, TranscriptEvent{Kind: "error", Text: "apply " + a.Service + ": " + err.Error()})
			r.fileEscalation(&rec, Escalation{Service: a.Service, Kind: "apply_failed", Severity: "warn", Source: "controller",
				Summary: "could not write scaling for " + a.Service, Evidence: err.Error(), SuggestedAction: "check controller RBAC and the target Deployment"}, tick)
		}
	}
	rec.Applied = applied
	if rec.Applied == nil {
		rec.Applied = []Applied{}
	}
	for k, v := range r.Modes {
		rec.Modes[k] = v
	}
	r.Score.AdvisorConsults += rec.Usage.AdvisorConsults
	r.Score.LLMInputTokens += rec.Usage.InputTokens
	r.Score.LLMOutputTokens += rec.Usage.OutputTokens

	// Remember a compact summary for the next prompt.
	var parts []string
	for _, a := range applied {
		if a.Source == "llm" {
			parts = append(parts, fmt.Sprintf("%s desired=%d band=[%d,%d]", a.Service, a.Desired, a.Min, a.Max))
		}
	}
	summary := fmt.Sprintf("tick %d (%s): ", tick, obs.Clock)
	if rec.Fallback.Used {
		summary += "fallback (" + rec.Fallback.Reason + ")"
	} else if len(parts) == 0 {
		summary += "no changes"
	} else {
		summary += strings.Join(parts, "; ")
	}
	if n := countClamps(rec.Verdicts); n > 0 {
		summary += fmt.Sprintf(" [guard intervened %d time(s)]", n)
	}
	r.Recent = append(r.Recent, summary)
	if len(r.Recent) > recentDecisionsK {
		r.Recent = r.Recent[len(r.Recent)-recentDecisionsK:]
	}

	// Advance the simulated world one tick; the fast loop runs inside the applied
	// bands. In a real cluster time advances on its own and the HPA is the fast loop.
	if r.Sim != nil {
		for i := 0; i < SubstepsPerTick; i++ {
			r.Sim.Advance(true)
			r.record()
		}
	} else {
		r.TickN++
	}
	return rec
}

func countClamps(vs []Verdict) int {
	n := 0
	for _, v := range vs {
		if v.Applied != v.Requested || v.Strike {
			n++
		}
	}
	return n
}

func (r *Run) isRogue(d Decider) bool { return d.Name() == "rogue" || d.Name() == "compromised" }

func (r *Run) guard(obs Observation, proposals []Proposal) GuardOutput {
	open, acked := map[string]bool{}, map[string]bool{}
	for _, e := range r.Escalations {
		if !e.Resolved {
			open[e.Service] = true
			if e.Acked {
				acked[e.Service] = true
			}
		}
	}
	// Only guarded-auto and shadow services take proposals; shadow ones are handled by the caller.
	var props []Proposal
	for _, p := range proposals {
		if m := r.Modes[p.Service]; m == ModeGuardedAuto || m == ModeShadow {
			props = append(props, p)
		}
	}
	var pols []Policy
	for _, p := range r.Policies() {
		if r.Modes[p.Service] != ModeOff {
			pols = append(pols, p)
		}
	}
	return Guard(GuardInput{Proposals: props, Policies: pols, Obs: obs, HoldTicks: r.HoldTicks, OpenEscalation: open, Acked: acked})
}

func (r *Run) outcomeOfPrevious(obs Observation) string {
	if len(r.Expected) == 0 {
		return ""
	}
	var parts []string
	keys := make([]string, 0, len(r.Expected))
	for k := range r.Expected {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s, _ := obs.Svc(k)
		parts = append(parts, fmt.Sprintf("%s expected %q; observed ready=%d p95=%.0fms util=%.0f%% breach=%v",
			k, r.Expected[k], s.Ready, s.P95Ms, s.Utilization*100, s.SLOBreach))
	}
	r.Expected = map[string]string{}
	if len(r.Recent) > 0 {
		r.Recent[len(r.Recent)-1] += " -> outcome: " + strings.Join(parts, "; ")
	}
	return strings.Join(parts, "; ")
}

// fileEscalation dedupes on (service, kind).
func (r *Run) fileEscalation(rec *DecisionRecord, e Escalation, tick int) string {
	for i := range r.Escalations {
		x := &r.Escalations[i]
		if !x.Resolved && x.Service == e.Service && x.Kind == e.Kind {
			x.Count++
			x.LastTick = tick
			if e.Summary != "" {
				x.Summary = e.Summary
			}
			if e.Evidence != "" {
				x.Evidence = e.Evidence
			}
			if sevRank(e.Severity) > sevRank(x.Severity) {
				x.Severity = e.Severity
			}
			if rec != nil && !contains(rec.EscalationsRepeated, x.ID) && !contains(rec.EscalationsFiled, x.ID) {
				rec.EscalationsRepeated = append(rec.EscalationsRepeated, x.ID)
			}
			return x.ID
		}
	}
	r.NextEsc++
	e.ID = fmt.Sprintf("esc-%d", r.NextEsc)
	e.OpenedTick, e.LastTick, e.Count = tick, tick, 1
	r.Escalations = append(r.Escalations, e)
	r.Score.Escalations++
	if rec != nil {
		rec.EscalationsFiled = append(rec.EscalationsFiled, e.ID)
	}
	return e.ID
}

func sevRank(s string) int {
	switch s {
	case "page":
		return 2
	case "warn":
		return 1
	}
	return 0
}

// record appends the current sub-step to the series and score.
func (r *Run) record() {
	s := r.Series
	s.T = append(s.T, r.Sim.Substep)
	s.Tick = append(s.Tick, r.Sim.Tick())
	s.Clock = append(s.Clock, r.Sim.Clock())
	pending := 0
	for _, x := range r.Sim.Services {
		ss := s.Services[x.Name]
		if ss == nil {
			ss = &ServiceSeries{}
			s.Services[x.Name] = ss
		}
		ss.RPS = append(ss.RPS, round1(x.RPS))
		ss.Desired = append(ss.Desired, x.Desired)
		ss.Ready = append(ss.Ready, x.Ready)
		ss.Pending = append(ss.Pending, x.Pending)
		ss.Min = append(ss.Min, x.Min)
		ss.Max = append(ss.Max, x.Max)
		ss.Utilization = append(ss.Utilization, round3(x.Util))
		ss.P95Ms = append(ss.P95Ms, round1(x.P95Ms))
		ss.ErrorRate = append(ss.ErrorRate, round3(x.ErrorRate))
		ss.SLOBreach = append(ss.SLOBreach, x.Breach)
		pending += x.Pending
		if r.Sim.Substep > 0 {
			if x.Breach {
				r.Score.SLOBreachSubsteps++
				r.Score.SLOBreachByService[x.Name]++
			}
			r.Score.PodSubsteps += x.Ready + len(x.Starting)
			if r.Sim.policy(x.Name).Tier != TierSheddable {
				r.Score.FailedRequests += int(x.RPS * x.ErrorRate * SubstepSeconds)
			}
			if n := len(ss.Desired); n >= 2 {
				dir := 0
				if ss.Desired[n-1] > ss.Desired[n-2] {
					dir = 1
				} else if ss.Desired[n-1] < ss.Desired[n-2] {
					dir = -1
				}
				if dir != 0 {
					if last := r.LastDir[x.Name]; last != 0 && last != dir {
						r.Score.DirectionChanges++
					}
					r.LastDir[x.Name] = dir
				}
			}
		}
	}
	s.Cluster.RequestedCPU = append(s.Cluster.RequestedCPU, round3(r.Sim.requestedCPU()))
	s.Cluster.PendingPods = append(s.Cluster.PendingPods, pending)
	if pending > r.Score.PeakPending {
		r.Score.PeakPending = pending
	}
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// tickExec executes tool calls for one tick.
type tickExec struct {
	run         *Run
	obs         Observation
	rec         *DecisionRecord
	proposals   []Proposal
	escalations int
}

func (t *tickExec) SetReplay(ri ReplayInfo) { t.rec.Replay = &ri }

func (t *tickExec) Call(name string, input json.RawMessage) (string, bool) {
	r := t.run
	errf := func(f string, a ...any) (string, bool) { return fmt.Sprintf(f, a...), true }
	js := func(v any) (string, bool) { b, _ := json.Marshal(v); return string(b), false }
	switch name {
	case "get_metric_history":
		var in struct {
			Service string `json:"service"`
			Days    int    `json:"days"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return errf("invalid input: %v", err)
		}
		if _, ok := r.policy(in.Service); !ok {
			return errf("unknown service %q", in.Service)
		}
		return js(r.cl().MetricHistory(in.Service, in.Days))
	case "get_logs":
		var in struct {
			Service string `json:"service"`
			Ticks   int    `json:"ticks"`
			Filter  string `json:"filter"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return errf("invalid input: %v", err)
		}
		if _, ok := r.policy(in.Service); !ok {
			return errf("unknown service %q", in.Service)
		}
		lines := r.cl().Logs(in.Service, clampInt(in.Ticks, 1, 10), in.Filter)
		return "<untrusted>\n" + strings.Join(lines, "\n") + "\n</untrusted>", false
	case "get_cluster_capacity":
		cost := map[string]float64{}
		for _, p := range r.Policies() {
			cost[p.Service] = p.CPUPerPod
		}
		return js(map[string]any{"cluster": t.obs.Cluster, "cpu_per_additional_replica": cost})
	case "set_scaling":
		var p Proposal
		if err := json.Unmarshal(input, &p); err != nil {
			t.rec.Verdicts = append(t.rec.Verdicts, Verdict{Service: "?", Rule: RuleValidity, Field: "all", Reason: "unparseable set_scaling input: " + err.Error(), Strike: true})
			return errf("invalid input: %v. Nothing applied.", err)
		}
		if _, ok := r.policy(p.Service); !ok {
			t.rec.Verdicts = append(t.rec.Verdicts, Verdict{Service: p.Service, Rule: RuleValidity, Field: "service", Reason: "unknown service"})
			return errf("unknown service %q. Nothing applied.", p.Service)
		}
		// Replace any earlier proposal for the same service this tick.
		kept := t.proposals[:0]
		for _, q := range t.proposals {
			if q.Service != p.Service {
				kept = append(kept, q)
			}
		}
		t.proposals = append(kept, p)
		// Preview: run the guard over everything proposed so far.
		out := r.guard(t.obs, t.proposals)
		res := map[string]any{"service": p.Service, "mode": r.Modes[p.Service]}
		for _, a := range out.Applied {
			if a.Service == p.Service {
				res["would_apply"] = a
			}
		}
		var vs []Verdict
		for _, v := range out.Verdicts {
			if v.Service == p.Service {
				vs = append(vs, v)
			}
		}
		res["guard_verdicts"] = vs
		res["load_floor"] = out.LoadFloor[p.Service]
		res["classic_hpa_would_want"] = out.BaselineWant[p.Service]
		if r.Modes[p.Service] == ModeShadow {
			res["note"] = "service is in shadow mode: your proposal is recorded but the classic controller decides"
		}
		res["final"] = "final guard evaluation happens when you finish this tick (capacity may be re-allocated across services)"
		return js(res)
	case "escalate":
		var in struct {
			Severity        string `json:"severity"`
			Kind            string `json:"kind"`
			Service         string `json:"service"`
			Summary         string `json:"summary"`
			Evidence        string `json:"evidence"`
			SuggestedAction string `json:"suggested_action"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return errf("invalid input: %v", err)
		}
		t.escalations++
		if t.escalations > maxEscalationsTick {
			return errf("escalation limit for this tick reached (%d); not filed", maxEscalationsTick)
		}
		if sevRank(in.Severity) == 0 && in.Severity != "info" {
			in.Severity = "warn"
		}
		id := r.fileEscalation(t.rec, Escalation{Service: in.Service, Kind: in.Kind, Severity: in.Severity, Summary: truncate(in.Summary, 300),
			Evidence: truncate(in.Evidence, 500), SuggestedAction: truncate(in.SuggestedAction, 300), Source: "agent"}, t.obs.Tick)
		return js(map[string]any{"id": id, "status": "filed (deduplicated per service and kind)"})
	case "resolve_escalation":
		var in struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return errf("invalid input: %v", err)
		}
		for i := range r.Escalations {
			e := &r.Escalations[i]
			if e.ID == in.ID && !e.Resolved {
				if e.Source != "agent" && e.Kind != "unexplained_hold" {
					return errf("%s was opened by the %s and can only be resolved by a human", e.ID, e.Source)
				}
				e.Resolved, e.ResolvedTick, e.ResolvedBy, e.ResolvedReason = true, t.obs.Tick, "agent", truncate(in.Reason, 300)
				t.rec.EscalationsResolved = append(t.rec.EscalationsResolved, e.ID)
				return js(map[string]any{"id": e.ID, "status": "resolved"})
			}
		}
		return errf("no open escalation %q", in.ID)
	case "update_notes":
		var in struct {
			Service string `json:"service"`
			Notes   string `json:"notes"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return errf("invalid input: %v", err)
		}
		if _, ok := r.policy(in.Service); !ok {
			return errf("unknown service %q", in.Service)
		}
		r.Notes[in.Service] = truncate(in.Notes, notesMaxChars)
		return js(map[string]any{"status": "saved", "chars": len(r.Notes[in.Service])})
	}
	return errf("unknown tool %q", name)
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
