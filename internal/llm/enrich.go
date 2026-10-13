package llm

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"swedishCards/internal/agent"
	"swedishCards/internal/model"
)

// Enricher fan-out: items are sent in batches of enrichBatchSize with at most
// parallelCalls in flight.
const (
	enrichBatchSize = 12
	parallelCalls   = 4
)

// --- public result types (shape used by the web handlers) ---

// EnrichedEntry is one row in Result.Entries.
type EnrichedEntry struct {
	SourceIndex        int
	English            string
	SuggestedClozeWord *string
	GrammarNote        *string
	TypoCorrection     *string
}

// ExampleSentence is one row in Result.ExampleSentences.
type ExampleSentence struct {
	SourceIndex int
	Swedish     string
	English     string
	TargetWord  string
}

// Result is what Enrich returns; entries are addressed by input index.
type Result struct {
	Entries          []EnrichedEntry
	ExampleSentences []ExampleSentence
}

// --- enricher wire types ---

type enrichInput struct {
	Index        int      `json:"index"`
	Kind         string   `json:"kind"` // word | phrase | verb | sentence
	Swedish      string   `json:"swedish"`
	NotesEnglish string   `json:"notes_english,omitempty"`
	Context      string   `json:"context,omitempty"`
	Problems     []string `json:"problems,omitempty"`
}

type enrichedItem struct {
	Index          int      `json:"index"`
	English        string   `json:"english"`
	GrammarNote    *string  `json:"grammar_note"`
	TypoCorrection *string  `json:"typo_correction"`
	ClozeWord      *string  `json:"cloze_word"`
	Example        *Example `json:"example"`
}

// Enrich fills in translation, grammar note, typo flag, cloze word and an
// example sentence for entries the heuristic parser already found (used by
// /admin/enrich-pending). Empty input short-circuits without any API call.
func (c *Client) Enrich(ctx context.Context, entries []model.ParsedEntry) (*Result, error) {
	if len(entries) == 0 {
		return &Result{}, nil
	}
	inputs := make([]enrichInput, len(entries))
	for i, e := range entries {
		inputs[i] = enrichInput{Index: i, Kind: PromptKind(e.Kind), Swedish: e.SwedishRaw, NotesEnglish: e.English}
	}
	items, err := c.enrichItems(ctx, inputs)
	if err != nil {
		return nil, err
	}

	res := &Result{}
	for i, it := range items {
		res.Entries = append(res.Entries, EnrichedEntry{
			SourceIndex:        i,
			English:            it.English,
			SuggestedClozeWord: it.ClozeWord,
			GrammarNote:        it.GrammarNote,
			TypoCorrection:     it.TypoCorrection,
		})
		if it.Example != nil {
			res.ExampleSentences = append(res.ExampleSentences, ExampleSentence{
				SourceIndex: i,
				Swedish:     it.Example.Swedish,
				English:     it.Example.English,
				TargetWord:  it.Example.TargetWord,
			})
		}
	}
	return res, nil
}

// enrichItems runs the enricher over inputs (whose Index must equal their
// position), validates every answer in Go, and gives failing items one repair
// round. The returned slice is aligned with inputs. Any first-round batch
// failure fails the whole call; repair is best-effort.
func (c *Client) enrichItems(ctx context.Context, inputs []enrichInput) ([]enrichedItem, error) {
	got, err := c.enrichBatches(ctx, inputs)
	if err != nil {
		return nil, err
	}

	out := make([]enrichedItem, len(inputs))
	var retry []enrichInput
	for i, in := range inputs {
		it, ok := got[i]
		if !ok {
			in.Problems = []string{"this item was missing from your previous answer"}
			retry = append(retry, in)
			continue
		}
		sanitize(in, &it)
		out[i] = it
		if ps := problems(in, it); len(ps) > 0 {
			slog.Info("enricher item failed validation", "swedish", in.Swedish, "problems", ps)
			in.Problems = ps
			retry = append(retry, in)
		}
	}

	if len(retry) > 0 {
		slog.Info("enricher repair round", "items", len(retry), "of", len(inputs))
		fixed, err := c.enrichBatches(ctx, retry)
		if err != nil {
			slog.Warn("enricher repair failed; keeping first answers", "err", err)
		}
		for _, in := range retry {
			it, ok := fixed[in.Index]
			if ok {
				sanitize(in, &it)
				if len(problems(in, it)) == 0 {
					out[in.Index] = it
					continue
				}
			}
			out[in.Index] = fallback(in, out[in.Index], it, ok)
		}
	}
	return out, nil
}

// fallback merges the best parts of the first answer and the (still failing)
// repaired answer: a valid example from either, and an English translation
// preferring a valid one, then the learner's own, then whatever we have.
func fallback(in enrichInput, first, repaired enrichedItem, haveRepair bool) enrichedItem {
	best := first
	if haveRepair {
		best = repaired
		if best.GrammarNote == nil {
			best.GrammarNote = first.GrammarNote
		}
	}
	best.English = ""
	for _, e := range []string{repaired.English, first.English, in.NotesEnglish} {
		if !needsTranslation(in.Swedish, e) {
			best.English = e
			break
		}
	}
	if best.English == "" {
		// Nothing passes the guard: the learner's own note beats a model answer.
		best.English = cmp.Or(strings.TrimSpace(in.NotesEnglish), first.English, repaired.English)
	}

	best.Example = nil // sanitize already cleared examples on sentence kinds
	for _, ex := range []*Example{repaired.Example, first.Example} {
		if ex != nil && len(ExampleProblems(in.Swedish, ex)) == 0 {
			best.Example = ex
			break
		}
	}
	return best
}

// PromptKind maps a stored entry kind to the four kinds the agents know:
// every sentence-like kind is presented as "sentence".
func PromptKind(k model.Kind) string {
	switch k {
	case model.KindSentenceUntranslated, model.KindExampleSentence:
		return string(model.KindSentence)
	}
	return string(k)
}

// enrichBatches sends inputs to the enricher in parallel batches and returns
// answers keyed by index. Answers for indices not in the batch are ignored.
func (c *Client) enrichBatches(ctx context.Context, inputs []enrichInput) (map[int]enrichedItem, error) {
	var batches [][]enrichInput
	for start := 0; start < len(inputs); start += enrichBatchSize {
		batches = append(batches, inputs[start:min(start+enrichBatchSize, len(inputs))])
	}
	results, err := agent.Map(ctx, parallelCalls, batches, func(ctx context.Context, batch []enrichInput) ([]enrichedItem, error) {
		payload, err := json.Marshal(map[string]any{"items": batch})
		if err != nil {
			return nil, err
		}
		out, err := agent.RunJSON[struct {
			Items []enrichedItem `json:"items"`
		}](ctx, c.run, enricherAgent, agent.UserText(string(payload)))
		if err != nil {
			return nil, err
		}
		want := make(map[int]bool, len(batch))
		for _, in := range batch {
			want[in.Index] = true
		}
		kept := out.Items[:0]
		for _, it := range out.Items {
			if want[it.Index] {
				kept = append(kept, it)
			}
		}
		return kept, nil
	})
	if err != nil {
		return nil, fmt.Errorf("enrich: %w", err)
	}
	got := make(map[int]enrichedItem, len(inputs))
	for _, batch := range results {
		for _, it := range batch {
			if _, dup := got[it.Index]; !dup {
				got[it.Index] = it
			}
		}
	}
	return got, nil
}
