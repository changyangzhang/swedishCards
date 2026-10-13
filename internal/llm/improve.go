package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"swedishCards/internal/agent"
)

// Card improver workflow: one tool-using agent that inspects a card, looks
// around the learner's deck, and proposes better content. Nothing is saved
// here — the caller shows the Suggestion and applies what the user accepts.

// Deck is the narrow view of the learner's deck the improver's tools need.
// Implemented by the web layer over the store, so llm never imports store.
type Deck interface {
	Search(ctx context.Context, query string, excludeEntryID int64, limit int) ([]DeckEntry, error)
	Entry(ctx context.Context, entryID int64) (*DeckEntry, error)
}

// DeckEntry is an entry as the improver sees it.
type DeckEntry struct {
	ID          int64     `json:"id"`
	Kind        string    `json:"kind"`    // a PromptKind
	Swedish     string    `json:"swedish"` // as written (swedish_raw)
	English     string    `json:"english"`
	GrammarNote string    `json:"grammar_note,omitempty"`
	Examples    []Example `json:"examples,omitempty"`
}

// Example is an example sentence for an entry (enricher output, improver
// output, and the examples already in the deck).
type Example struct {
	Swedish    string `json:"swedish"`
	English    string `json:"english"`
	TargetWord string `json:"target_word"`
}

// CardContext is the card being improved plus its entry.
type CardContext struct {
	Front string // what the card shows (usually the entry's Swedish)
	Back  string // the card's English
	Entry DeckEntry
}

// Suggestion is the improver's proposal. A nil field means "keep as is".
type Suggestion struct {
	English     *string
	GrammarNote *string
	Example     *Example
	Duplicates  []Duplicate
	Summary     string
}

// Duplicate is another deck entry the improver thinks overlaps this card.
type Duplicate struct {
	EntryID int64  `json:"entry_id"`
	Swedish string `json:"swedish"`
}

// HasChanges reports whether there is anything to accept.
func (s *Suggestion) HasChanges() bool {
	return s.English != nil || s.GrammarNote != nil || s.Example != nil
}

const improverInstructions = `You are a Swedish-language tutor reviewing ONE flashcard in a B1/B2 learner's spaced-repetition deck. Propose improvements only where they are clearly better; otherwise keep what is there.

You get the card as JSON: its Swedish front, English back, kind, grammar note, existing example sentences, and "related_entries" — deck entries already found by searching for the headword and its English meaning.

Improve:
- english:      a better English translation (more accurate, more natural, or covering the main senses, comma-separated). ENGLISH ONLY. Null if the current one is fine.
- grammar_note: one concise, genuinely useful sentence (conjugation pattern, en/ett gender, plural, irregularity, register, common collocation). Null if the current note is fine or nothing is notable.
- example:      for kinds word/phrase/verb, ONE new natural Swedish example sentence (5-12 words) that is different from the existing examples and shows typical usage. target_word is the headword exactly as it appears in the sentence (same inflection). english is its translation, ENGLISH ONLY. Null for kind sentence, or if the existing examples already cover it well.

Tools:
- search_deck: search the learner's deck by Swedish or English text, beyond related_entries. Use it (only if needed) to find more duplicates or near-duplicates, keep translations consistent with related entries, or find other deck words to reuse in the example sentence.
- get_entry: full details (grammar note, examples) of a deck entry found via search_deck.
- check_example: validates a candidate example sentence. You MUST call it before proposing an example, and only propose an example it accepts (fix and re-check if it reports problems).

Also return:
- duplicates: deck entries (from related_entries or search_deck results) that mean the same thing as this card, so the learner can delete one. Empty if none.
- summary:    1-2 short sentences in English telling the learner what you changed and why, or that the card already looks good.

Use modern standard Swedish (rikssvenska).
`

var improverSchema = agent.Obj(map[string]any{
	"english":      agent.NullStr,
	"grammar_note": agent.NullStr,
	"example":      agent.NullObj(exampleSchema),
	"duplicates": agent.Arr(agent.Obj(map[string]any{
		"entry_id": agent.Int,
		"swedish":  agent.Str,
	})),
	"summary": agent.Str,
})

// Improve runs the card improver agent on cc, using deck for its tools.
func (c *Client) Improve(ctx context.Context, deck Deck, cc *CardContext) (*Suggestion, error) {
	headword := cc.Entry.Swedish
	seen := map[int64]bool{} // entries the agent actually saw (prefetched or via tools)

	// Prefetch the searches the agent would always start with (headword and
	// main English meaning) so it doesn't spend an LLM turn on them.
	var related []DeckEntry
	for _, q := range []string{
		strings.TrimPrefix(strings.ToLower(headword), "att "),
		strings.TrimPrefix(strings.TrimSpace(strings.Split(cc.Back, ",")[0]), "to "),
	} {
		res, err := deck.Search(ctx, q, cc.Entry.ID, 5)
		if err != nil {
			return nil, fmt.Errorf("improve: search deck: %w", err)
		}
		for _, e := range res {
			if !seen[e.ID] {
				seen[e.ID] = true
				related = append(related, e)
			}
		}
	}

	tools := []agent.Tool{
		{
			Name:        "search_deck",
			Description: "Search the learner's deck for entries whose Swedish or English contains the query (case-insensitive substring). Returns up to 10 entries.",
			Params:      agent.Obj(map[string]any{"query": agent.Str}),
			Fn: func(ctx context.Context, args json.RawMessage) (any, error) {
				var a struct{ Query string }
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, err
				}
				res, err := deck.Search(ctx, a.Query, cc.Entry.ID, 10)
				if err != nil {
					return nil, err
				}
				for _, e := range res {
					seen[e.ID] = true
				}
				return map[string]any{"entries": res}, nil
			},
		},
		{
			Name:        "get_entry",
			Description: "Get one deck entry by id, including its grammar note and example sentences.",
			Params:      agent.Obj(map[string]any{"id": agent.Int}),
			Fn: func(ctx context.Context, args json.RawMessage) (any, error) {
				var a struct{ ID int64 }
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, err
				}
				e, err := deck.Entry(ctx, a.ID)
				if err != nil {
					return nil, err
				}
				if e == nil {
					return nil, fmt.Errorf("no entry with id %d", a.ID)
				}
				seen[e.ID] = true
				return e, nil
			},
		},
		{
			Name:        "check_example",
			Description: "Validate a candidate example sentence for this card. Returns ok=true or a list of problems to fix.",
			Params:      exampleSchema,
			Fn: func(_ context.Context, args json.RawMessage) (any, error) {
				var ex Example
				if err := json.Unmarshal(args, &ex); err != nil {
					return nil, err
				}
				ps := ExampleProblems(headword, &ex)
				return map[string]any{"ok": len(ps) == 0, "problems": ps}, nil
			},
		},
	}

	a := &agent.Agent{
		Name:         "improver",
		Instructions: improverInstructions,
		MaxTokens:    8192,
		Tools:        tools,
		Schema:       improverSchema,
	}
	payload, err := json.Marshal(map[string]any{
		"front":           cc.Front,
		"back":            cc.Back,
		"kind":            cc.Entry.Kind,
		"grammar_note":    cc.Entry.GrammarNote,
		"examples":        cc.Entry.Examples,
		"related_entries": related,
	})
	if err != nil {
		return nil, err
	}

	out, err := agent.RunJSON[struct {
		English     *string     `json:"english"`
		GrammarNote *string     `json:"grammar_note"`
		Example     *Example    `json:"example"`
		Duplicates  []Duplicate `json:"duplicates"`
		Summary     string      `json:"summary"`
	}](ctx, c.run, a, agent.UserText(string(payload)))
	if err != nil {
		return nil, fmt.Errorf("improve: %w", err)
	}

	// Go-side QA: drop anything invalid or unchanged.
	s := &Suggestion{Summary: strings.TrimSpace(out.Summary)}
	if e := trimmed(out.English); e != nil && ValidEnglish(headword, *e) && !strings.EqualFold(*e, strings.TrimSpace(cc.Back)) {
		s.English = e
	}
	if g := trimmed(out.GrammarNote); g != nil && *g != strings.TrimSpace(cc.Entry.GrammarNote) {
		s.GrammarNote = g
	}
	if ex := out.Example; ex != nil && cc.Entry.Kind != "sentence" &&
		len(ExampleProblems(headword, ex)) == 0 && !hasExample(cc.Entry.Examples, ex.Swedish) {
		s.Example = &Example{
			Swedish:    strings.TrimSpace(ex.Swedish),
			English:    strings.TrimSpace(ex.English),
			TargetWord: cleanToken(strings.TrimSpace(ex.TargetWord)),
		}
	}
	for _, d := range out.Duplicates {
		if seen[d.EntryID] && d.EntryID != cc.Entry.ID {
			s.Duplicates = append(s.Duplicates, d)
		}
	}
	return s, nil
}

// ValidEnglish reports whether english looks like a real English translation
// of swedish (not empty, not echoed Swedish).
func ValidEnglish(swedish, english string) bool { return !needsTranslation(swedish, english) }

func hasExample(exs []Example, swedish string) bool {
	for _, e := range exs {
		if strings.EqualFold(strings.TrimSpace(e.Swedish), strings.TrimSpace(swedish)) {
			return true
		}
	}
	return false
}

func trimmed(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	if t == "" {
		return nil
	}
	return &t
}
