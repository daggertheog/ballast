package ballast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// AnthropicDecider is the live agent: an executor model with an optional advisor,
// driven by a bounded manual tool loop so every call can be logged and validated.
type AnthropicDecider struct {
	Client    anthropic.Client
	Executor  string
	Advisor   string // "" or "none" disables
	MaxRounds int
	MaxTokens int64
}

func NewAnthropicDecider(apiKey, executor, advisor string) *AnthropicDecider {
	opts := []option.RequestOption{option.WithMaxRetries(1)}
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	return &AnthropicDecider{Client: anthropic.NewClient(opts...), Executor: executor, Advisor: advisor, MaxRounds: 6, MaxTokens: 4000}
}

func (a *AnthropicDecider) Name() string { return "live" }

func (a *AnthropicDecider) advisorOn() bool { return a.Advisor != "" && a.Advisor != "none" }

func (a *AnthropicDecider) tools(specs []ToolSpec) []anthropic.BetaToolUnionParam {
	var out []anthropic.BetaToolUnionParam
	for _, s := range specs {
		t := anthropic.BetaToolParam{
			Name:        s.Name,
			Description: anthropic.String(s.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: s.Properties, Required: s.Required},
			Strict:      anthropic.Bool(true),
		}
		t.InputSchema.ExtraFields = map[string]any{"additionalProperties": false}
		out = append(out, anthropic.BetaToolUnionParam{OfTool: &t})
	}
	if len(out) > 0 {
		out[len(out)-1].OfTool.CacheControl = anthropic.BetaCacheControlEphemeralParam{}
	}
	if a.advisorOn() {
		out = append(out, anthropic.BetaToolUnionParam{OfAdvisorTool20260301: &anthropic.BetaAdvisorTool20260301Param{
			Model:     anthropic.Model(a.Advisor),
			MaxUses:   anthropic.Int(1),
			MaxTokens: anthropic.Int(1500),
		}})
	}
	return out
}

// Decide runs one tick. Any API error, refusal, truncation or exhausted round budget
// is returned as an error so the controller falls back to the classic formula.
func (a *AnthropicDecider) Decide(ctx context.Context, req DecideRequest, exec ToolExec) (res DecideResult, err error) {
	start := time.Now()
	defer func() { res.Usage.LatencyMs = time.Since(start).Milliseconds() }()

	tools := a.tools(req.Tools)
	var betas []anthropic.AnthropicBeta
	if a.advisorOn() {
		betas = append(betas, anthropic.AnthropicBetaAdvisorTool2026_03_01)
	}
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(req.Prompt))}
	system := []anthropic.BetaTextBlockParam{{Text: req.System, CacheControl: anthropic.BetaCacheControlEphemeralParam{}}}

	for round := 0; round < a.MaxRounds; round++ {
		roundStart := time.Now()
		var resp *anthropic.BetaMessage
		resp, err = a.Client.Beta.Messages.New(ctx, anthropic.BetaMessageNewParams{
			Model:        anthropic.Model(a.Executor),
			MaxTokens:    a.MaxTokens,
			System:       system,
			Messages:     messages,
			Tools:        tools,
			Betas:        betas,
			OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortLow},
		})
		if err != nil {
			var apiErr *anthropic.Error
			if errors.As(err, &apiErr) {
				return res, fmt.Errorf("LLM API error %d: %s", apiErr.StatusCode, truncate(apiErr.Error(), 300))
			}
			return res, fmt.Errorf("LLM call failed: %w", err)
		}
		res.Usage.RoundMs = append(res.Usage.RoundMs, time.Since(roundStart).Milliseconds())
		res.Usage.InputTokens += resp.Usage.InputTokens
		res.Usage.OutputTokens += resp.Usage.OutputTokens
		res.Usage.CacheReadTokens += resp.Usage.CacheReadInputTokens

		switch resp.StopReason {
		case "refusal":
			return res, fmt.Errorf("model refused the request")
		case "max_tokens":
			return res, fmt.Errorf("model hit max_tokens before finishing")
		}

		messages = append(messages, resp.ToParam())
		var results []anthropic.BetaContentBlockParamUnion
		for _, block := range resp.Content {
			switch b := block.AsAny().(type) {
			case anthropic.BetaTextBlock:
				if b.Text != "" {
					res.Transcript = append(res.Transcript, TranscriptEvent{Kind: "text", Text: b.Text})
				}
			case anthropic.BetaToolUseBlock:
				raw := json.RawMessage(b.JSON.Input.Raw())
				var parsed any
				if json.Unmarshal(raw, &parsed) != nil {
					parsed = string(raw)
				}
				res.Transcript = append(res.Transcript, TranscriptEvent{Kind: "tool_use", Name: b.Name, Input: parsed})
				out, isErr := exec.Call(b.Name, raw)
				res.Transcript = append(res.Transcript, TranscriptEvent{Kind: "tool_result", Name: b.Name, Output: out, IsError: isErr})
				results = append(results, anthropic.NewBetaToolResultBlock(b.ID, out, isErr))
			case anthropic.BetaAdvisorToolResultBlock:
				res.Usage.AdvisorConsults++
				ev := TranscriptEvent{Kind: "advisor", Model: a.Advisor}
				switch b.Content.Type {
				case "advisor_result":
					t := b.Content.Text
					ev.Advice = &t
				case "advisor_redacted_result":
					ev.Redacted = true
				default:
					e := string(b.Content.ErrorCode)
					if e == "" {
						e = b.Content.Type
					}
					ev.Error = &e
				}
				res.Transcript = append(res.Transcript, ev)
			}
		}
		if resp.StopReason != "tool_use" || len(results) == 0 {
			return res, nil
		}
		messages = append(messages, anthropic.NewBetaUserMessage(results...))
	}
	return res, fmt.Errorf("tool loop exceeded %d rounds", a.MaxRounds)
}
