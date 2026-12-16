package agent_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"swedishCards/internal/agent"
)

// TestLive_ToolRoundTrip hits the real OpenAI API; skipped unless
// OPENAI_API_KEY is set:
//
//	OPENAI_API_KEY=sk-... go test ./internal/agent -run Live -v
func TestLive_ToolRoundTrip(t *testing.T) {
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		t.Skip("set OPENAI_API_KEY to run the live test")
	}
	model := os.Getenv("OPENAI_MODEL")
	if model == "" {
		model = "gpt-5.4-mini"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	called := false
	a := &agent.Agent{
		Name:         "live_probe",
		Instructions: "Call lookup_gender for the noun, then answer using its result.",
		MaxTokens:    4000,
		Schema:       agent.Obj(map[string]any{"noun": agent.Str, "article": agent.EnumStr("en", "ett")}),
		Tools: []agent.Tool{{
			Name:        "lookup_gender",
			Description: "Returns the grammatical gender article (en/ett) of a Swedish noun.",
			Params:      agent.Obj(map[string]any{"noun": agent.Str}),
			Fn: func(_ context.Context, args json.RawMessage) (any, error) {
				called = true
				return map[string]string{"article": "ett"}, nil
			},
		}},
	}
	out, err := agent.RunJSON[struct {
		Noun, Article string
	}](ctx, agent.NewRunner(key, model), a, agent.UserText("hus"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !called {
		t.Errorf("tool was not called")
	}
	if out.Article != "ett" {
		t.Errorf("article = %q, want ett", out.Article)
	}
	t.Logf("output: %+v", out)
}
