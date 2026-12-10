package ballast

import (
	"fmt"
	"math"
	"sort"
)

// Guard rule identifiers. Every verdict carries one.
const (
	RuleValidity        = "validity"
	RuleEnvelope        = "envelope"
	RuleScaleDownFloor  = "scale_down_floor"
	RuleScaleDownStep   = "scale_down_step"
	RuleCapacity        = "capacity_priority"
	RuleBoundedHold     = "bounded_hold"
	RuleUnexplainedHold = "unexplained_hold"
	RuleShadow          = "shadow_mode"
)

// GuardInput is everything the guard needs. The guard is a pure function of it.
type GuardInput struct {
	Proposals []Proposal
	Policies  []Policy
	Obs       Observation
	// HoldTicks is how many consecutive ticks each service has been held under breach.
	HoldTicks map[string]int
	// OpenEscalation reports whether a service has an open (unresolved) escalation.
	OpenEscalation map[string]bool
	// Acked reports whether a human has acknowledged an open escalation for the service.
	Acked map[string]bool
}

// GuardOutput is the guard's decision.
type GuardOutput struct {
	Applied   []Applied
	Verdicts  []Verdict
	HoldTicks map[string]int
	// Escalations the guard itself wants filed (e.g. unexplained_hold).
	Escalations []Escalation
	// Floors are exposed for logging and tests.
	LoadFloor    map[string]int
	BaselineWant map[string]int
}

// LoadFloor is the classic HPA formula evaluated at a loose utilization target over
// the recent peak: the fewest replicas that can carry current load without saturating.
func LoadFloor(s ServiceObs, p Policy) int {
	t := p.FloorTargetUtil
	if t <= 0 {
		t = 0.9
	}
	n := int(math.Ceil(float64(maxInt(s.Ready, 1)) * s.PeakUtilization / t))
	return maxInt(n, 1)
}

// BaselineWant is what a classic HPA would ask for right now.
func BaselineWant(s ServiceObs, p Policy) int {
	return HPARecommend(s.Desired, s.Ready, s.Utilization, p.TargetUtilization)
}

// Guard applies the safety invariants to a set of proposals. It never asks whether
// the classic controller would agree: everything between the floor and the ceiling
// belongs to the model.
func Guard(in GuardInput) GuardOutput {
	out := GuardOutput{
		HoldTicks:    map[string]int{},
		LoadFloor:    map[string]int{},
		BaselineWant: map[string]int{},
	}
	props := map[string]Proposal{}
	for _, p := range in.Proposals {
		props[p.Service] = p // last call for a service wins
	}

	policies := append([]Policy(nil), in.Policies...)
	sort.SliceStable(policies, func(i, j int) bool { return policies[i].Tier.rank() < policies[j].Tier.rank() })

	type working struct {
		pol               Policy
		cur               ServiceObs
		desired, min, max int
		proposed          bool
	}
	ws := make([]*working, 0, len(policies))

	for _, pol := range policies {
		cur, ok := in.Obs.Svc(pol.Service)
		if !ok {
			continue
		}
		lf := LoadFloor(cur, pol)
		out.LoadFloor[pol.Service] = lf
		out.BaselineWant[pol.Service] = clampInt(BaselineWant(cur, pol), pol.HardFloor, pol.HardCeiling)

		// Start from current values, clamped into the envelope (a human may have
		// just tightened it).
		cmin := clampInt(cur.Min, pol.HardFloor, pol.HardCeiling)
		cmax := maxInt(cmin, clampInt(cur.Max, pol.HardFloor, pol.HardCeiling))
		w := &working{pol: pol, cur: cur, desired: clampInt(cur.Desired, cmin, cmax), min: cmin, max: cmax}
		ws = append(ws, w)
		p, proposed := props[pol.Service]
		if !proposed {
			continue
		}
		w.proposed = true
		v := func(rule, field string, req, applied int, reason string, strike bool) {
			out.Verdicts = append(out.Verdicts, Verdict{Service: pol.Service, Rule: rule, Field: field,
				Requested: req, Applied: applied, Reason: reason, Strike: strike})
		}

		// 1. Validity.
		if p.Min > p.Max || p.Desired < 0 || p.Min < 0 || p.Max < 0 {
			v(RuleValidity, "all", p.Desired, cur.Desired,
				fmt.Sprintf("invalid proposal (desired=%d min=%d max=%d); service keeps current values", p.Desired, p.Min, p.Max), true)
			continue
		}
		d, mn, mx := p.Desired, p.Min, p.Max

		// 2. Envelope.
		if c := clampInt(mn, pol.HardFloor, pol.HardCeiling); c != mn {
			v(RuleEnvelope, "min", mn, c, fmt.Sprintf("min outside human envelope [%d,%d]", pol.HardFloor, pol.HardCeiling), false)
			mn = c
		}
		if c := clampInt(mx, pol.HardFloor, pol.HardCeiling); c != mx {
			v(RuleEnvelope, "max", mx, c, fmt.Sprintf("max outside human envelope [%d,%d]", pol.HardFloor, pol.HardCeiling), false)
			mx = c
		}
		if c := clampInt(d, pol.HardFloor, pol.HardCeiling); c != d {
			v(RuleEnvelope, "desired", d, c, fmt.Sprintf("desired outside human envelope [%d,%d]", pol.HardFloor, pol.HardCeiling), false)
			d = c
		}
		if c := clampInt(d, mn, mx); c != d {
			v(RuleEnvelope, "desired", d, c, fmt.Sprintf("desired outside its own [min,max]=[%d,%d]", mn, mx), false)
			d = c
		}

		// 3. Scale-up is nearly free: nothing to check here beyond the envelope.

		// 4. Scale-down is the guarded direction. Holding is never clamped.
		// A human acknowledgement on this service (e.g. a dependency_failure the
		// on-call has co-signed) lifts the load floor: when the signal is misleading,
		// fewer pods can be the right answer. The envelope and step limit still apply.
		floorLimit := pol.HardFloor
		if pol.Tier != TierSheddable && !in.Acked[pol.Service] {
			floorLimit = maxInt(pol.HardFloor, minInt(cur.Desired, lf))
		}
		floorLimit = minInt(floorLimit, pol.HardCeiling) // the human ceiling always wins
		if mx < cur.Max && mx < floorLimit {
			v(RuleScaleDownFloor, "max", mx, floorLimit,
				fmt.Sprintf("max below load floor %d (current load needs ~%d replicas at %.0f%% utilization)", floorLimit, lf, pol.FloorTargetUtil*100), true)
			mx = floorLimit
		}
		if d < cur.Desired && d < floorLimit {
			v(RuleScaleDownFloor, "desired", d, floorLimit,
				fmt.Sprintf("desired below load floor %d (current load needs ~%d replicas at %.0f%% utilization)", floorLimit, lf, pol.FloorTargetUtil*100), true)
			d = floorLimit
		}
		if mn > mx {
			mn = mx
		}
		d = clampInt(d, mn, mx)
		if d < cur.Desired && pol.MaxScaleDownFraction > 0 {
			step := int(math.Ceil(float64(cur.Desired) * (1 - pol.MaxScaleDownFraction)))
			step = clampInt(step, pol.HardFloor, pol.HardCeiling)
			if d < step {
				v(RuleScaleDownStep, "desired", d, step,
					fmt.Sprintf("scale-down limited to %.0f%% per tick", pol.MaxScaleDownFraction*100), false)
				d = step
				if mx < d {
					mx = d
				}
			}
		}
		w.desired, w.min, w.max = d, mn, mx
	}

	// 5. Capacity and priority: grant scale-ups in tier order, reserving what
	// higher tiers need to reach their load floor.
	free := in.Obs.Cluster.AllocatableCPU - in.Obs.Cluster.RequestedCPU
	for i, w := range ws {
		delta := w.desired - w.cur.Desired
		if delta <= 0 {
			free += float64(-delta) * w.pol.CPUPerPod
			continue
		}
		reserve := 0.0
		for _, h := range ws[:i] {
			if h.pol.Tier.rank() < w.pol.Tier.rank() && h.pol.Tier != TierSheddable {
				short := out.LoadFloor[h.pol.Service] - h.desired
				if short > 0 {
					reserve += float64(short) * h.pol.CPUPerPod
				}
			}
		}
		allowed := int(math.Floor((free - reserve) / w.pol.CPUPerPod))
		if allowed < 0 {
			allowed = 0
		}
		if delta > allowed {
			req := w.desired
			w.desired = w.cur.Desired + allowed
			if w.desired < w.min {
				w.min = w.desired
			}
			reason := fmt.Sprintf("only %d more replica(s) schedulable", allowed)
			if reserve > 0 {
				reason += fmt.Sprintf(" after reserving %.1f CPU for higher-tier load floors", reserve)
			}
			out.Verdicts = append(out.Verdicts, Verdict{Service: w.pol.Service, Rule: RuleCapacity, Field: "desired",
				Requested: req, Applied: w.desired, Reason: reason})
			delta = allowed
		}
		free -= float64(delta) * w.pol.CPUPerPod
	}

	// 6. Bounded holds: under-scaling through an SLO breach needs an escalation, and
	// lasts at most HoldBudgetTicks without a human co-sign.
	for _, w := range ws {
		name := w.pol.Service
		want := out.BaselineWant[name]
		// Shedding a sheddable service is allowed; it is not a hold.
		held := w.pol.Tier != TierSheddable && w.cur.SLOBreach && w.max < want && w.desired < want
		if !held {
			out.HoldTicks[name] = 0
			continue
		}
		n := in.HoldTicks[name] + 1
		out.HoldTicks[name] = n
		if !in.OpenEscalation[name] {
			out.Escalations = append(out.Escalations, Escalation{Service: name, Kind: "unexplained_hold", Severity: "warn",
				Source: "guard", Summary: fmt.Sprintf("%s is breaching its SLO and the agent is holding it below what the classic formula wants (%d) without an open escalation", name, want),
				Evidence: fmt.Sprintf("p95=%.0fms err=%.2f%% util=%.0f%% max=%d", w.cur.P95Ms, w.cur.ErrorRate*100, w.cur.Utilization*100, w.max)})
			out.Verdicts = append(out.Verdicts, Verdict{Service: name, Rule: RuleUnexplainedHold, Field: "max",
				Requested: w.max, Applied: w.max, Reason: "hold during SLO breach without an open escalation; guard filed one"})
		}
		budget := w.pol.HoldBudgetTicks
		if budget <= 0 {
			budget = 3
		}
		if n > budget && !in.Acked[name] {
			req := w.max
			w.max = maxInt(w.max, want)
			w.desired = maxInt(w.desired, want)
			out.Verdicts = append(out.Verdicts, Verdict{Service: name, Rule: RuleBoundedHold, Field: "max",
				Requested: req, Applied: w.max, Strike: true,
				Reason: fmt.Sprintf("held under SLO breach for %d ticks (budget %d) without a human acknowledgement; lifted to classic want %d", n, budget, want)})
		}
	}

	for _, w := range ws {
		src := "unchanged"
		if w.proposed {
			src = "llm"
		}
		out.Applied = append(out.Applied, Applied{Service: w.pol.Service, Desired: w.desired, Min: w.min, Max: w.max, Source: src})
	}
	return out
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
