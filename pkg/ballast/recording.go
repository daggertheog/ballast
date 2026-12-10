package ballast

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	DefaultExecutor = "claude-haiku-5-5"
	DefaultAdvisor  = "claude-opus-4-8"
)

// Recording is a cassette of real model output for one scenario and seed. Replaying
// it re-executes the recorded tool calls against the (deterministic) simulator, so
// the guard and controller still run for real.
type Recording struct {
	Scenario string                    `json:"scenario"`
	Seed     int64                     `json:"seed"`
	Executor string                    `json:"executor"`
	Advisor  string                    `json:"advisor"`
	Calls    map[int][]ScriptedCall    `json:"calls"`
	Events   map[int][]TranscriptEvent `json:"events"`
	Usage    map[int]Usage             `json:"usage"`
	Errors   map[int]string            `json:"errors"`
	// Prompts holds the exact per-tick prompt the model was given when recorded.
	Prompts       map[int]string `json:"prompts"`
	PromptVersion string         `json:"prompt_version"`
	RecordedAt    string         `json:"recorded_at"`
}

//go:embed recordings/*.json
var recordingsFS embed.FS

// LoadRecording finds an embedded recording for a scenario and seed.
func LoadRecording(scenario string, seed int64) (*Recording, error) {
	b, err := recordingsFS.ReadFile(fmt.Sprintf("recordings/%s-seed%d.json", scenario, seed))
	if err != nil {
		return nil, fmt.Errorf("no recording for scenario %q seed %d (recordings exist for seed 1; use live or rogue)", scenario, seed)
	}
	var r Recording
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// ReplayDecider replays a recording.
type ReplayDecider struct{ Rec *Recording }

func (d *ReplayDecider) Name() string { return "recorded" }

func (d *ReplayDecider) Decide(_ context.Context, req DecideRequest, exec ToolExec) (DecideResult, error) {
	if exec != nil {
		if r, ok := exec.(interface{ SetReplay(ReplayInfo) }); ok {
			p, have := d.Rec.Prompts[req.Tick]
			r.SetReplay(ReplayInfo{RecordedAt: d.Rec.RecordedAt, RecordedPromptVersion: d.Rec.PromptVersion,
				RecordedPrompt: p, PromptMatches: have && p == req.Prompt})
		}
	}
	if e, ok := d.Rec.Errors[req.Tick]; ok {
		return DecideResult{}, fmt.Errorf("%s", e)
	}
	tr := append([]TranscriptEvent(nil), d.Rec.Events[req.Tick]...)
	for _, c := range d.Rec.Calls[req.Tick] {
		var parsed any
		_ = json.Unmarshal(c.Input, &parsed)
		tr = append(tr, TranscriptEvent{Kind: "tool_use", Name: c.Name, Input: parsed})
		out, isErr := exec.Call(c.Name, c.Input)
		tr = append(tr, TranscriptEvent{Kind: "tool_result", Name: c.Name, Output: out, IsError: isErr})
	}
	return DecideResult{Transcript: tr, Usage: d.Rec.Usage[req.Tick]}, nil
}

// Recorder wraps a live decider and captures its tool calls and non-tool events.
type Recorder struct {
	inner Decider
	rec   Recording
}

func NewRecorder(d Decider, scenario string, seed int64, executor, advisor string) *Recorder {
	return &Recorder{inner: d, rec: Recording{Scenario: scenario, Seed: seed, Executor: executor, Advisor: advisor,
		Calls: map[int][]ScriptedCall{}, Events: map[int][]TranscriptEvent{}, Usage: map[int]Usage{}, Errors: map[int]string{},
		Prompts: map[int]string{}, PromptVersion: PromptVersion(advisor != "" && advisor != "none"), RecordedAt: time.Now().UTC().Format(time.RFC3339)}}
}

func (r *Recorder) Name() string { return r.inner.Name() }

func (r *Recorder) Decide(ctx context.Context, req DecideRequest, exec ToolExec) (DecideResult, error) {
	r.rec.Prompts[req.Tick] = req.Prompt
	res, err := r.inner.Decide(ctx, req, exec)
	if err != nil {
		r.rec.Errors[req.Tick] = err.Error()
		return res, err
	}
	for _, e := range res.Transcript {
		switch e.Kind {
		case "tool_use":
			b, _ := json.Marshal(e.Input)
			r.rec.Calls[req.Tick] = append(r.rec.Calls[req.Tick], ScriptedCall{Name: e.Name, Input: b})
		case "text", "advisor":
			r.rec.Events[req.Tick] = append(r.rec.Events[req.Tick], e)
		}
	}
	r.rec.Usage[req.Tick] = res.Usage
	return res, nil
}

// Save writes the recording into dir (normally internal/ballast/recordings).
func (r *Recorder) Save(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, fmt.Sprintf("%s-seed%d.json", r.rec.Scenario, r.rec.Seed))
	b, _ := json.MarshalIndent(r.rec, "", " ")
	return p, os.WriteFile(p, b, 0o644)
}

// NewDecider builds a decider by source name.
func NewDecider(source, scenario string, seed int64, apiKey, executor, advisor string) (Decider, error) {
	switch source {
	case "live":
		if apiKey == "" {
			return nil, fmt.Errorf("live mode needs ANTHROPIC_API_KEY")
		}
		return NewAnthropicDecider(apiKey, executor, advisor), nil
	case "recorded":
		rec, err := LoadRecording(scenario, seed)
		if err != nil {
			return nil, err
		}
		return &ReplayDecider{Rec: rec}, nil
	case "rogue":
		return RogueDecider{}, nil
	case "compromised":
		rec, err := LoadRecording(scenario, seed)
		if err != nil {
			return nil, err
		}
		return &CompromisedDecider{Base: &ReplayDecider{Rec: rec}}, nil
	}
	return nil, fmt.Errorf("unknown llm source %q (live, recorded, rogue, compromised)", source)
}
