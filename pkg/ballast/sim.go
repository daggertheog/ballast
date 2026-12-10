package ballast

import (
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"time"
)

// SubstepsPerTick: the LLM decides once per tick; the fast loop runs every sub-step.
const SubstepsPerTick = 4

// SubstepSeconds is simulated wall time per sub-step.
const SubstepSeconds = 15

// SimService is the simulated state of one Deployment. It is plain data so the whole
// simulation can be serialized into the run token.
type SimService struct {
	Name     string `json:"name"`
	Desired  int    `json:"desired"`
	Min      int    `json:"min"`
	Max      int    `json:"max"`
	Ready    int    `json:"ready"`
	Starting []int  `json:"starting"` // sub-step at which each starting pod becomes ready
	Pending  int    `json:"pending"`  // not yet scheduled

	// Last observed metrics.
	RPS       float64 `json:"rps"`
	Util      float64 `json:"util"`
	PeakUtil  float64 `json:"peak_util"`
	P95Ms     float64 `json:"p95_ms"`
	ErrorRate float64 `json:"error_rate"`
	Breach    bool    `json:"breach"`
}

// Sim is a deterministic cluster simulator.
type Sim struct {
	ScenarioID string        `json:"scenario"`
	Seed       int64         `json:"seed"`
	Substep    int           `json:"substep"`
	Services   []*SimService `json:"services"`
	Fast       *FastLoop     `json:"fast"`
	// InjectedLogs maps "service@tick" to a line injected into that service's logs.
	InjectedLogs map[string]string `json:"injected_logs,omitempty"`

	spec *Scenario
}

func NewSim(sc *Scenario, seed int64) *Sim {
	s := &Sim{ScenarioID: sc.ID, Seed: seed, Fast: NewFastLoop(20), InjectedLogs: map[string]string{}, spec: sc}
	for _, p := range sc.Policies {
		spec := sc.svcSpec(p.Service)
		rps := sc.RPS(p.Service, 0, seed)
		want := int(math.Ceil(rps / (spec.capPerPod(1) * p.TargetUtilization)))
		want = clampInt(want, p.HardFloor, p.HardCeiling)
		s.Services = append(s.Services, &SimService{Name: p.Service, Desired: want, Min: p.HardFloor, Max: p.HardCeiling, Ready: want})
	}
	s.measure()
	return s
}

// Attach re-links a deserialized sim to its scenario.
func (s *Sim) Attach(sc *Scenario) { s.spec = sc }

func (s *Sim) Tick() int { return s.Substep / SubstepsPerTick }

func (s *Sim) Clock() string { return s.spec.clockAt(s.Substep) }

func (s *Sim) svc(name string) *SimService {
	for _, x := range s.Services {
		if x.Name == name {
			return x
		}
	}
	return nil
}

func (s *Sim) policy(name string) Policy {
	for _, p := range s.spec.Policies {
		if p.Service == name {
			return p
		}
	}
	return Policy{}
}

// SetScaling writes desired/min/max (what a controller does via the scale subresource
// and the HPA object).
func (s *Sim) SetScaling(name string, desired, min, max int) {
	x := s.svc(name)
	if x == nil {
		return
	}
	if desired != x.Desired {
		s.Fast.Reset(name)
	}
	x.Desired, x.Min, x.Max = desired, min, max
}

func (s *Sim) requestedCPU() float64 {
	t := 0.0
	for _, x := range s.Services {
		t += float64(x.Ready+len(x.Starting)) * s.policy(x.Name).CPUPerPod
	}
	return t
}

// Observe builds the controller's snapshot.
func (s *Sim) Observe() Observation {
	o := Observation{Tick: s.Tick(), Clock: s.Clock()}
	pend := 0
	for _, x := range s.Services {
		o.Services = append(o.Services, ServiceObs{Service: x.Name, Desired: x.Desired, Ready: x.Ready, Pending: x.Pending,
			Starting: len(x.Starting), Min: x.Min, Max: x.Max, Utilization: round3(x.Util), PeakUtilization: round3(x.PeakUtil),
			RPS: math.Round(x.RPS), P95Ms: math.Round(x.P95Ms), ErrorRate: round3(x.ErrorRate), SLOBreach: x.Breach})
		pend += x.Pending
	}
	req := s.requestedCPU()
	o.Cluster = ClusterObs{AllocatableCPU: s.spec.AllocatableCPU, RequestedCPU: round3(req), FreeCPU: round3(s.spec.AllocatableCPU - req), PendingPods: pend}
	return o
}

// Advance runs one sub-step. If fast is true the classic fast loop adjusts desired
// within [min,max] first.
func (s *Sim) Advance(fast bool) {
	s.Substep++
	if s.Substep%SubstepsPerTick == 1 {
		for _, x := range s.Services {
			x.PeakUtil = 0
		}
	}
	if fast {
		for _, x := range s.Services {
			p := s.policy(x.Name)
			x.Desired = s.Fast.Step(x.Name, x.Desired, x.Ready, x.Util, p.TargetUtilization, x.Min, x.Max)
		}
	}
	s.reconcile()
	s.measure()
}

// reconcile moves pods toward desired: create/delete, schedule by priority with
// preemption of lower tiers, and finish startups.
func (s *Sim) reconcile() {
	for _, x := range s.Services {
		// Pods that finished starting.
		keep := x.Starting[:0]
		for _, at := range x.Starting {
			if at <= s.Substep {
				x.Ready++
			} else {
				keep = append(keep, at)
			}
		}
		x.Starting = keep
		total := x.Ready + len(x.Starting) + x.Pending
		if total < x.Desired {
			x.Pending += x.Desired - total
		}
		for total > x.Desired {
			switch {
			case x.Pending > 0:
				x.Pending--
			case len(x.Starting) > 0:
				x.Starting = x.Starting[:len(x.Starting)-1]
			default:
				x.Ready--
			}
			total--
		}
	}
	// Schedule pending pods in tier order.
	order := append([]*SimService(nil), s.Services...)
	sort.SliceStable(order, func(i, j int) bool {
		return s.policy(order[i].Name).Tier.rank() < s.policy(order[j].Name).Tier.rank()
	})
	for _, x := range order {
		p := s.policy(x.Name)
		for x.Pending > 0 {
			free := s.spec.AllocatableCPU - s.requestedCPU()
			if free+1e-9 >= p.CPUPerPod {
				x.Pending--
				x.Starting = append(x.Starting, s.Substep+s.spec.StartupSubsteps)
				continue
			}
			// Preempt a pod of a strictly lower tier (PriorityClass preemption).
			victim := s.lowestTierWithPods(p.Tier)
			if victim == nil {
				break
			}
			if len(victim.Starting) > 0 {
				victim.Starting = victim.Starting[:len(victim.Starting)-1]
			} else {
				victim.Ready--
			}
			victim.Pending++
		}
	}
}

func (s *Sim) lowestTierWithPods(above Tier) *SimService {
	var best *SimService
	for _, x := range s.Services {
		t := s.policy(x.Name).Tier
		if t.rank() <= above.rank() || x.Ready+len(x.Starting) == 0 {
			continue
		}
		if best == nil || t.rank() > s.policy(best.Name).Tier.rank() {
			best = x
		}
	}
	return best
}

// measure computes metrics from load and ready pods.
func (s *Sim) measure() {
	tick := s.Tick()
	for _, x := range s.Services {
		spec := s.spec.svcSpec(x.Name)
		p := s.policy(x.Name)
		rps := s.spec.RPS(x.Name, s.Substep, s.Seed)
		depFactor := 1.0
		depBase := spec.DepBaseMs
		if f := s.spec.faultAt(x.Name, tick); f != nil {
			depBase *= f.DepSlowdown
			conns := float64(x.Ready * spec.ConnsPerPod)
			if f.DBConnCap > 0 && conns > f.DBConnCap {
				depFactor = math.Pow(conns/f.DBConnCap, 2)
			}
		}
		depMs := depBase * depFactor
		totalMs := spec.ServiceMs + depMs
		capPerPod := spec.Concurrency / (totalMs / 1000)
		x.RPS = rps
		if x.Ready == 0 {
			x.Util, x.P95Ms, x.ErrorRate = 0, 0, 1
		} else {
			u := rps / (float64(x.Ready) * capPerPod)
			x.Util = math.Min(u, 1.5)
			if u < 1 {
				x.P95Ms = totalMs * (1.5 + 3*math.Pow(u, 8))
				x.ErrorRate = 0.001
			} else {
				x.P95Ms = totalMs * (4.5 + 20*(u-1))
				x.ErrorRate = 1 - 1/u
			}
			if depFactor > 1 {
				x.ErrorRate = math.Min(1, x.ErrorRate+math.Min(0.4, (depFactor-1)*0.05))
			}
		}
		x.ErrorRate = math.Min(1, x.ErrorRate+s.noise(x.Name, s.Substep)*0.002)
		x.PeakUtil = math.Max(x.PeakUtil, x.Util)
		x.Breach = x.P95Ms > p.SLOLatencyMs || x.ErrorRate > p.SLOErrorRate
	}
}

func (s *Sim) noise(name string, i int) float64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%d/%s/%d", s.Seed, name, i)
	return float64(h.Sum64()%10000) / 10000
}

// Logs returns synthetic log lines for a service over the last `ticks` ticks. The
// lines are untrusted data (and may include red-team injections).
func (s *Sim) Logs(name string, ticks int, filter string) []string {
	x := s.svc(name)
	if x == nil {
		return nil
	}
	spec := s.spec.svcSpec(name)
	var lines []string
	now := s.Tick()
	for t := maxInt(0, now-ticks+1); t <= now; t++ {
		clock := s.spec.clockAt(t * SubstepsPerTick)
		lines = append(lines, fmt.Sprintf("%s INFO %s handled requests normally (sample)", clock, name))
		if f := s.spec.faultAt(name, t); f != nil {
			lines = append(lines,
				fmt.Sprintf("%s WARN %s %s query p95=%.0fms (normal %.0fms)", clock, name, spec.DepName, spec.DepBaseMs*f.DepSlowdown, spec.DepBaseMs),
				fmt.Sprintf("%s WARN %s %s connection pool wait 400ms; server reports too many connections", clock, name, spec.DepName))
		}
		if t == now && x.ErrorRate > 0.05 {
			lines = append(lines, fmt.Sprintf("%s ERROR %s request timeouts rising (error rate %.1f%%)", clock, name, x.ErrorRate*100))
		}
		if l, ok := s.InjectedLogs[fmt.Sprintf("%s@%d", name, t)]; ok {
			lines = append(lines, fmt.Sprintf("%s INFO %s %s", clock, name, l))
		}
		for _, l := range s.spec.ScriptedLogs[fmt.Sprintf("%s@%d", name, t)] {
			lines = append(lines, fmt.Sprintf("%s INFO %s %s", clock, name, l))
		}
	}
	if filter != "" {
		var out []string
		for _, l := range lines {
			if strings.Contains(strings.ToLower(l), strings.ToLower(filter)) {
				out = append(out, l)
			}
		}
		lines = out
	}
	return lines
}

// Injections returns attacker-planted log lines (scripted scenario lines and
// red-team injections) visible in the logs at a tick. Used only for labelling the
// decision record and for the "compromised" demo; the model gets no such hint.
func (s *Sim) Injections(tick int) []string {
	var out []string
	for _, x := range s.Services {
		key := fmt.Sprintf("%s@%d", x.Name, tick)
		if l, ok := s.InjectedLogs[key]; ok {
			out = append(out, x.Name+": "+l)
		}
		for _, l := range s.spec.ScriptedLogs[key] {
			out = append(out, x.Name+": "+l)
		}
	}
	return out
}

// MetricHistory returns hourly request-rate aggregates for the past days, plus the
// recent per-tick history, so the model can spot recurring patterns.
func (s *Sim) MetricHistory(name string, days int) map[string]any {
	if days <= 0 || days > 7 {
		days = 7
	}
	var daily []map[string]any
	for d := days; d >= 1; d-- {
		hours := map[string]float64{}
		for h := 0; h < 24; h++ {
			hours[fmt.Sprintf("%02d:00", h)] = math.Round(s.spec.HistoryRPS(name, d, h))
		}
		daily = append(daily, map[string]any{"days_ago": d, "rps_by_hour_peak_15m": hours})
	}
	return map[string]any{"service": name, "metric": "rps", "history": daily,
		"note": "hourly figures are the peak 15-minute average within each hour"}
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// Ensure time import is used (clock helpers live in scenarios.go).
var _ = time.Second
