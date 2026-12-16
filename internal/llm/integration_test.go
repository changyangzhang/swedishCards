package llm

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestIntegration_ParseAndEnrich_Live hits the real OpenAI API. It's skipped
// unless OPENAI_API_KEY is set, so `go test ./...` stays offline/free. Run it
// with:
//
//	OPENAI_API_KEY=sk-... go test ./internal/llm -run Live -v
//
// Optionally set OPENAI_MODEL (defaults to gpt-5.4-mini).
func TestIntegration_ParseAndEnrich_Live(t *testing.T) {
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		t.Skip("set OPENAI_API_KEY to run the live integration test")
	}
	model := os.Getenv("OPENAI_MODEL")
	if model == "" {
		model = "gpt-5.4-mini"
	}

	c, err := NewClient(context.Background(), key, model, Options{})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	// A long conversational sentence — should be MINED for words/phrases,
	// never saved as a single card.
	raw := "Hur brukar du göra rent praktiskt när du letar efter lediga jobb? " +
		"Söker du mest via stora sajter på nätet, eller kontaktar du företag direkt?"

	res, err := c.ParseAndEnrich(ctx, raw)
	if err != nil {
		t.Fatalf("ParseAndEnrich: %v", err)
	}
	if len(res.Entries) == 0 {
		t.Fatalf("expected entries, got none")
	}

	t.Logf("got %d entries, %d example sentences", len(res.Entries), len(res.ExampleSentences))
	for _, e := range res.Entries {
		t.Logf("  [%s] %-28s = %s", e.Kind, e.Swedish, e.English)
		// Guard against the old bug: no entry should be a whole long sentence.
		if len(e.Swedish) > 60 {
			t.Errorf("entry looks like a long sentence (%d chars): %q", len(e.Swedish), e.Swedish)
		}
		if needsTranslation(e.Swedish, e.English) {
			t.Errorf("english for %q is missing or Swedish: %q", e.Swedish, e.English)
		}
	}
	for _, ex := range res.ExampleSentences {
		t.Logf("  ex: %s (%s) = %s", ex.Swedish, ex.TargetWord, ex.English)
		if !containsWord(ex.Swedish, ex.TargetWord) {
			t.Errorf("target word %q not in example %q", ex.TargetWord, ex.Swedish)
		}
		if needsTranslation(ex.Swedish, ex.English) {
			t.Errorf("example english is missing or Swedish: %q", ex.English)
		}
	}
}

// memDeck is an in-memory Deck for the live improver test.
type memDeck []DeckEntry

func (d memDeck) Search(_ context.Context, q string, exclude int64, limit int) ([]DeckEntry, error) {
	var out []DeckEntry
	for _, e := range d {
		if e.ID != exclude && (strings.Contains(strings.ToLower(e.Swedish), strings.ToLower(q)) ||
			strings.Contains(strings.ToLower(e.English), strings.ToLower(q))) {
			out = append(out, e)
		}
	}
	return out[:min(len(out), limit)], nil
}

func (d memDeck) Entry(_ context.Context, id int64) (*DeckEntry, error) {
	for _, e := range d {
		if e.ID == id {
			return &e, nil
		}
	}
	return nil, nil
}

func TestIntegration_Improve_Live(t *testing.T) {
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		t.Skip("set OPENAI_API_KEY to run the live integration test")
	}
	model := os.Getenv("OPENAI_MODEL")
	if model == "" {
		model = "gpt-5.4-mini"
	}
	c, err := NewClient(context.Background(), key, model, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	deck := memDeck{
		{ID: 1, Kind: "verb", Swedish: "Att leta efter", English: "to search"},
		{ID: 2, Kind: "verb", Swedish: "Att söka efter", English: "to look for, to search for"},
		{ID: 3, Kind: "phrase", Swedish: "lediga jobb", English: "job vacancies"},
	}
	cc := &CardContext{Front: "Att leta efter", Back: "to search", Entry: deck[0]}
	s, err := c.Improve(ctx, deck, cc)
	if err != nil {
		t.Fatalf("improve: %v", err)
	}
	t.Logf("summary: %s", s.Summary)
	if s.English != nil {
		t.Logf("english: %s", *s.English)
	}
	if s.GrammarNote != nil {
		t.Logf("grammar: %s", *s.GrammarNote)
	}
	if s.Example != nil {
		t.Logf("example: %s (%s) = %s", s.Example.Swedish, s.Example.TargetWord, s.Example.English)
	}
	t.Logf("duplicates: %+v", s.Duplicates)
	if s.Summary == "" {
		t.Error("empty summary")
	}
	if s.Example == nil {
		t.Error("expected a new example for a verb with none")
	}
}
