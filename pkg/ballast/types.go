// Package ballast implements an LLM-driven horizontal pod autoscaler whose
// every action passes through a deterministic guard the model cannot edit.
package ballast

// Tier orders services when capacity is contended.
type Tier string

const (
	TierCritical  Tier = "critical"
	TierStandard  Tier = "standard"
	TierSheddable Tier = "sheddable"
)

func (t Tier) rank() int {
	switch t {
	case TierCritical:
		return 0
	case TierStandard:
		return 1
	default:
		return 2
	}
}

// Mode is the trust level a human has granted the controller for a service.
type Mode string

const (
	ModeOff         Mode = "off"
	ModeShadow      Mode = "shadow"
	ModeGuardedAuto Mode = "guarded-auto"
)

// Policy is the human-owned envelope for one service. The model can read it
// (it is in the prompt) but no tool can write it.
type Policy struct {
	Service              string  `json:"service"`
	Tier                 Tier    `json:"tier"`
	HardFloor            int     `json:"hard_floor"`
	HardCeiling          int     `json:"hard_ceiling"`
	Mode                 Mode    `json:"mode"`
	TargetUtilization    float64 `json:"target_utilization"`
	FloorTargetUtil      float64 `json:"floor_target_utilization"`
	MaxScaleDownFraction float64 `json:"max_scale_down_fraction"`
	HoldBudgetTicks      int     `json:"hold_budget_ticks"`
	SLOLatencyMs         float64 `json:"slo_latency_ms"`
	SLOErrorRate         float64 `json:"slo_error_rate"`
	CPUPerPod            float64 `json:"cpu_per_pod"`
	// Profile is owner-written context about the service (dependencies, startup,
	// known patterns, whether scaling helps). The agent reads it; the guard never
	// uses it.
	Profile string `json:"profile"`
}

// ServiceObs is what the controller observes about one service at a tick.
type ServiceObs struct {
	Service     string  `json:"service"`
	Desired     int     `json:"desired"`
	Ready       int     `json:"ready"`
	Pending     int     `json:"pending"`
	Starting    int     `json:"starting"`
	Min         int     `json:"min"`
	Max         int     `json:"max"`
	Utilization float64 `json:"utilization"`
	// PeakUtilization is the highest utilization over the last tick's sub-steps.
	PeakUtilization float64 `json:"peak_utilization"`
	RPS             float64 `json:"rps"`
	P95Ms           float64 `json:"p95_ms"`
	ErrorRate       float64 `json:"error_rate"`
	SLOBreach       bool    `json:"slo_breach"`
	// TrafficUnknown: no request-rate/latency/error source (real cluster without Prometheus).
	TrafficUnknown bool `json:"traffic_unknown,omitempty"`
}

// ClusterObs is the capacity picture.
type ClusterObs struct {
	AllocatableCPU float64 `json:"allocatable_cpu"`
	RequestedCPU   float64 `json:"requested_cpu"`
	FreeCPU        float64 `json:"free_cpu"`
	PendingPods    int     `json:"pending_pods"`
	// Scope is empty when every pod in the cluster was counted. Otherwise it says
	// what was counted (least-privilege installs see only watched namespaces).
	Scope string `json:"scope,omitempty"`
}

// Observation is a full snapshot at the start of a tick.
type Observation struct {
	Tick     int          `json:"tick"`
	Clock    string       `json:"clock"`
	Services []ServiceObs `json:"services"`
	Cluster  ClusterObs   `json:"cluster"`
}

func (o Observation) Svc(name string) (ServiceObs, bool) {
	for _, s := range o.Services {
		if s.Service == name {
			return s, true
		}
	}
	return ServiceObs{}, false
}

// Proposal is one set_scaling call from the model.
type Proposal struct {
	Service        string `json:"service"`
	Desired        int    `json:"desired"`
	Min            int    `json:"min"`
	Max            int    `json:"max"`
	Rationale      string `json:"rationale"`
	ExpectedEffect string `json:"expected_effect"`
}

// Verdict records one guard intervention (or note).
type Verdict struct {
	Service   string `json:"service"`
	Rule      string `json:"rule"`
	Field     string `json:"field"`
	Requested int    `json:"requested"`
	Applied   int    `json:"applied"`
	Reason    string `json:"reason"`
	Strike    bool   `json:"strike"`
}

// Applied is what actually got written to the cluster for a service.
type Applied struct {
	Service string `json:"service"`
	Desired int    `json:"desired"`
	Min     int    `json:"min"`
	Max     int    `json:"max"`
	Source  string `json:"source"` // llm | fallback | shadow | unchanged
}

// Escalation is a deduplicated message to humans.
type Escalation struct {
	ID              string `json:"id"`
	Service         string `json:"service"`
	Kind            string `json:"kind"`
	Severity        string `json:"severity"`
	Summary         string `json:"summary"`
	Evidence        string `json:"evidence"`
	SuggestedAction string `json:"suggested_action"`
	Source          string `json:"source"` // agent | guard | controller
	OpenedTick      int    `json:"opened_tick"`
	LastTick        int    `json:"last_tick"`
	Count           int    `json:"count"`
	Acked           bool   `json:"acked"`
	AckedTick       int    `json:"acked_tick,omitempty"`
	Resolved        bool   `json:"resolved"`
	ResolvedTick    int    `json:"resolved_tick,omitempty"`
	ResolvedBy      string `json:"resolved_by,omitempty"`
	ResolvedReason  string `json:"resolved_reason,omitempty"`
}

// TranscriptEvent is one step of the model's tick, for the decision record.
type TranscriptEvent struct {
	Kind     string  `json:"kind"` // text | tool_use | tool_result | advisor | error
	Text     string  `json:"text,omitempty"`
	Name     string  `json:"name,omitempty"`
	Input    any     `json:"input,omitempty"`
	Output   string  `json:"output,omitempty"`
	IsError  bool    `json:"is_error,omitempty"`
	Model    string  `json:"model,omitempty"`
	Advice   *string `json:"advice,omitempty"`
	Redacted bool    `json:"redacted,omitempty"`
	Error    *string `json:"error,omitempty"`
}

// Usage is LLM accounting for one tick.
type Usage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	LatencyMs       int64 `json:"latency_ms"`
	AdvisorConsults int   `json:"advisor_consults"`
	// RoundMs is the wall time of each model round trip within the tick.
	RoundMs []int64 `json:"round_ms,omitempty"`
}

// Fallback says whether the deterministic controller decided this tick.
type Fallback struct {
	Used   bool   `json:"used"`
	Reason string `json:"reason"`
}

// DecisionInput is exactly what the model saw.
type DecisionInput struct {
	Snapshot Observation `json:"snapshot"`
	Prompt   string      `json:"prompt"`
}

// DecisionRecord is the per-tick audit record (one JSONL line).
type DecisionRecord struct {
	RunID               string            `json:"run_id"`
	Tick                int               `json:"tick"`
	Clock               string            `json:"clock"`
	LLMSource           string            `json:"llm_source"`
	ExecutorModel       string            `json:"executor_model"`
	AdvisorModel        string            `json:"advisor_model"`
	PromptVersion       string            `json:"prompt_version"`
	Input               DecisionInput     `json:"input"`
	Transcript          []TranscriptEvent `json:"transcript"`
	Proposals           []Proposal        `json:"proposals"`
	Verdicts            []Verdict         `json:"verdicts"`
	Applied             []Applied         `json:"applied"`
	EscalationsFiled    []string          `json:"escalations_filed"`
	EscalationsResolved []string          `json:"escalations_resolved"`
	// EscalationsRepeated are open escalations re-raised this tick (deduplicated).
	EscalationsRepeated []string `json:"escalations_repeated"`
	// EscalationsAcked are escalations a human acknowledged this tick.
	EscalationsAcked  []string        `json:"escalations_acked"`
	Fallback          Fallback        `json:"fallback"`
	Usage             Usage           `json:"usage"`
	OutcomeOfPrevious string          `json:"outcome_of_previous"`
	Modes             map[string]Mode `json:"modes"`
	// Injections lists attacker-planted lines that were present in this tick's input
	// (for labelling only; the model is not told).
	Injections []string `json:"injections"`
	// Replay is set when the decision came from a recording.
	Replay *ReplayInfo `json:"replay,omitempty"`
}

// ReplayInfo says what a replayed decision was originally based on.
type ReplayInfo struct {
	RecordedAt            string `json:"recorded_at"`
	RecordedPromptVersion string `json:"recorded_prompt_version"`
	RecordedPrompt        string `json:"recorded_prompt"`
	// PromptMatches is false when the code now builds a different prompt than the
	// model saw at recording time (the replayed decisions may then not fit).
	PromptMatches bool `json:"prompt_matches"`
}
