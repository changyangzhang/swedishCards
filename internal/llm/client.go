package llm

import (
	"context"
	"errors"

	"github.com/openai/openai-go/v3/option"

	"swedishCards/internal/agent"
)

// Client runs the app's AI workflows — import (Extractor → Enricher),
// re-enrichment (Enricher), and the card improver — as agents on the OpenAI
// Responses API. Orchestration is plain Go; see import.go and enrich.go.
type Client struct {
	run *agent.Runner
}

// Options lets callers (mostly tests) pass extra SDK request options, e.g.
// option.WithBaseURL pointing at a fake server.
type Options struct {
	RequestOptions []option.RequestOption
}

// NewClient constructs a Client. Returns an error if apiKey is empty. No
// network call happens here.
func NewClient(_ context.Context, apiKey, model string, opts Options) (*Client, error) {
	if apiKey == "" {
		return nil, errors.New("missing OPENAI_API_KEY")
	}
	return &Client{run: agent.NewRunner(apiKey, model, opts.RequestOptions...)}, nil
}
