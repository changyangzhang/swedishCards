// Package agent is a small agent runner on top of the OpenAI Responses API
// (openai-go v3). An Agent is a set of instructions, optional function tools,
// and an optional strict JSON output schema; Run drives the tool-call loop
// until the model returns a final answer. Orchestration (which agent runs
// when) is left to the caller — this package knows nothing about Swedish.
package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

// Tool is a function the model may call. Params is a strict JSON schema
// (build it with Obj); Fn receives the raw JSON arguments and returns any
// JSON-marshalable value, which is sent back to the model.
type Tool struct {
	Name        string
	Description string
	Params      map[string]any
	Fn          func(ctx context.Context, args json.RawMessage) (any, error)
}

// Agent is one specialist: instructions + tools + output schema.
type Agent struct {
	Name         string // also the JSON schema name and prompt-cache key
	Instructions string
	Model        string                 // "" = runner default
	Effort       shared.ReasoningEffort // "" = low
	MaxTokens    int64                  // 0 = API default; counts reasoning tokens too
	MaxTurns     int                    // 0 = 6; only matters for agents with tools
	Tools        []Tool
	Schema       map[string]any // nil = free-form text output
}

// Runner holds the API client shared by all agents.
type Runner struct {
	client openai.Client
	model  string
}

// NewRunner builds a Runner. The SDK retries 408/409/429/5xx with backoff;
// pass option.WithMaxRetries to override (tests use 0).
func NewRunner(apiKey, model string, opts ...option.RequestOption) *Runner {
	base := []option.RequestOption{option.WithAPIKey(apiKey), option.WithMaxRetries(3)}
	return &Runner{client: openai.NewClient(append(base, opts...)...), model: model}
}

// Run executes the agent on input and returns its final output text. Tool
// calls are executed and fed back via previous_response_id until the model
// stops calling tools; the last allowed turn forces a final answer.
func (r *Runner) Run(ctx context.Context, a *Agent, input responses.ResponseInputParam) (string, error) {
	start := time.Now()
	hasTools := len(a.Tools) > 0
	p := responses.ResponseNewParams{
		Model:          cmp.Or(a.Model, r.model),
		Instructions:   openai.String(a.Instructions),
		Input:          responses.ResponseNewParamsInputUnion{OfInputItemList: input},
		Reasoning:      shared.ReasoningParam{Effort: cmp.Or(a.Effort, shared.ReasoningEffortLow)},
		Store:          openai.Bool(hasTools), // previous_response_id needs a stored response
		PromptCacheKey: openai.String(a.Name), // parallel batches share the instruction prefix
	}
	if a.MaxTokens > 0 {
		p.MaxOutputTokens = openai.Int(a.MaxTokens)
	}
	if a.Schema != nil {
		p.Text = responses.ResponseTextConfigParam{Format: responses.ResponseFormatTextConfigUnionParam{
			OfJSONSchema: &responses.ResponseFormatTextJSONSchemaConfigParam{
				Name:   a.Name,
				Schema: a.Schema,
				Strict: openai.Bool(true),
			},
		}}
	}
	tools := make(map[string]Tool, len(a.Tools))
	for _, t := range a.Tools {
		tools[t.Name] = t
		p.Tools = append(p.Tools, responses.ToolUnionParam{OfFunction: &responses.FunctionToolParam{
			Name:        t.Name,
			Description: openai.String(t.Description),
			Parameters:  t.Params,
			Strict:      openai.Bool(true),
		}})
	}

	maxTurns := cmp.Or(a.MaxTurns, 6)
	var inTok, outTok int64
	for turn := 1; turn <= maxTurns; turn++ {
		if hasTools && turn == maxTurns {
			p.ToolChoice = responses.ResponseNewParamsToolChoiceUnion{
				OfToolChoiceMode: openai.Opt(responses.ToolChoiceOptionsNone),
			}
		}
		resp, err := r.client.Responses.New(ctx, p)
		if err != nil {
			return "", fmt.Errorf("%s: %w", a.Name, err)
		}
		inTok += resp.Usage.InputTokens
		outTok += resp.Usage.OutputTokens
		if resp.Status == responses.ResponseStatusIncomplete {
			return "", fmt.Errorf("%s: response incomplete (%s)", a.Name, resp.IncompleteDetails.Reason)
		}

		var results responses.ResponseInputParam
		for _, item := range resp.Output {
			if item.Type != "function_call" {
				continue
			}
			fc := item.AsFunctionCall()
			results = append(results, responses.ResponseInputItemUnionParam{
				OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
					CallID: openai.String(fc.CallID),
					Output: responses.ResponseInputItemFunctionCallOutputOutputUnionParam{
						OfString: openai.String(callTool(ctx, tools, fc.Name, fc.Arguments)),
					},
				},
			})
		}
		if len(results) == 0 {
			slog.Info("agent run", "agent", a.Name, "turns", turn,
				"in_tok", inTok, "out_tok", outTok, "dur", time.Since(start).Round(time.Millisecond))
			if txt := resp.OutputText(); txt != "" {
				return txt, nil
			}
			return "", fmt.Errorf("%s: empty output", a.Name)
		}
		// instructions/tools/text.format aren't inherited via
		// previous_response_id, but p still carries them, so they're re-sent.
		p.PreviousResponseID = openai.String(resp.ID)
		p.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: results}
	}
	return "", fmt.Errorf("%s: exceeded %d turns", a.Name, maxTurns)
}

// callTool runs one tool call. It never fails the run: errors go back to the
// model as {"error": "..."} so it can recover or answer without the tool.
func callTool(ctx context.Context, tools map[string]Tool, name, args string) string {
	t, ok := tools[name]
	if !ok {
		return `{"error":"unknown tool"}`
	}
	v, err := t.Fn(ctx, json.RawMessage(args))
	if err != nil {
		v = map[string]string{"error": err.Error()}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"tool result not serialisable"}`
	}
	return string(b)
}

// RunJSON runs the agent and decodes its (schema-constrained) output into T.
func RunJSON[T any](ctx context.Context, r *Runner, a *Agent, input responses.ResponseInputParam) (T, error) {
	var v T
	txt, err := r.Run(ctx, a, input)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal([]byte(txt), &v); err != nil {
		return v, fmt.Errorf("%s: decode output: %w (raw=%s)", a.Name, err, truncate(txt, 300))
	}
	return v, nil
}

// UserText wraps plain text as a single user message.
func UserText(s string) responses.ResponseInputParam {
	return responses.ResponseInputParam{
		responses.ResponseInputItemParamOfMessage(s, responses.EasyInputMessageRoleUser),
	}
}

// UserParts builds a single user message from multiple content parts (e.g.
// an instruction plus an image or PDF).
func UserParts(parts ...responses.ResponseInputContentUnionParam) responses.ResponseInputParam {
	return responses.ResponseInputParam{
		responses.ResponseInputItemParamOfMessage(
			responses.ResponseInputMessageContentListParam(parts),
			responses.EasyInputMessageRoleUser,
		),
	}
}

// TextPart, ImagePart and FilePart are content-part constructors for UserParts.
// dataURI is a "data:<mime>;base64,..." string.
func TextPart(s string) responses.ResponseInputContentUnionParam {
	return responses.ResponseInputContentUnionParam{OfInputText: &responses.ResponseInputTextParam{Text: s}}
}

func ImagePart(dataURI string) responses.ResponseInputContentUnionParam {
	return responses.ResponseInputContentUnionParam{OfInputImage: &responses.ResponseInputImageParam{
		Detail:   responses.ResponseInputImageDetailHigh,
		ImageURL: openai.String(dataURI),
	}}
}

func FilePart(filename, dataURI string) responses.ResponseInputContentUnionParam {
	return responses.ResponseInputContentUnionParam{OfInputFile: &responses.ResponseInputFileParam{
		Filename: openai.String(filename),
		FileData: openai.String(dataURI),
	}}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
