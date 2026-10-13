package llm

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"swedishCards/internal/agent/agenttest"
	"swedishCards/internal/model"
)

// fakeLLM routes requests by agent (text.format.name) to per-agent handlers,
// which receive the decoded user payload.
type fakeLLM struct {
	mu        sync.Mutex
	extractor func(agenttest.Request) any
	enricher  func(items []enrichInput) []map[string]any
	enrichIn  [][]enrichInput // every enricher call's items, in arrival order
}

func newFake(t *testing.T, f *fakeLLM) (*Client, *agenttest.Server) {
	t.Helper()
	srv := agenttest.New(t, func(r agenttest.Request) any {
		switch r.SchemaName() {
		case "extractor":
			return f.extractor(r)
		case "enricher":
			var in struct{ Items []enrichInput }
			if err := json.Unmarshal([]byte(r.UserText()), &in); err != nil {
				t.Errorf("enricher payload: %v", err)
			}
			f.mu.Lock()
			f.enrichIn = append(f.enrichIn, in.Items)
			f.mu.Unlock()
			return agenttest.JSON("enr", map[string]any{"items": f.enricher(in.Items)})
		}
		t.Errorf("unexpected agent %q", r.SchemaName())
		return agenttest.Text("x", "{}")
	})
	c, err := NewClient(context.Background(), "test-key", "gpt-5-mini", Options{RequestOptions: srv.Options()})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return c, srv
}

func ptr(s string) *string { return &s }

// goodEnrich answers every item validly.
func goodEnrich(items []enrichInput) []map[string]any {
	out := []map[string]any{}
	for _, in := range items {
		it := map[string]any{"index": in.Index, "english": "to look for", "grammar_note": nil, "typo_correction": nil, "cloze_word": nil, "example": nil}
		if in.Kind == "sentence" {
			it["english"] = "How are things?"
			it["cloze_word"] = "läget"
		} else {
			it["example"] = map[string]any{"swedish": "Jag brukar leta efter jobb på nätet.", "english": "I usually look for jobs online.", "target_word": "leta"}
		}
		out = append(out, it)
	}
	return out
}

func TestEnrich_EmptyInputSkipsAPI(t *testing.T) {
	c := &Client{} // no runner; must not be touched on empty input
	res, err := c.Enrich(context.Background(), nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(res.Entries) != 0 || len(res.ExampleSentences) != 0 {
		t.Errorf("expected empty result, got %+v", res)
	}
	pr, err := c.ParseAndEnrich(context.Background(), "  \n ")
	if err != nil || len(pr.Entries) != 0 {
		t.Errorf("ParseAndEnrich empty: %+v %v", pr, err)
	}
}

func TestEnrich_MapsBySourceIndex(t *testing.T) {
	f := &fakeLLM{enricher: func(items []enrichInput) []map[string]any {
		return []map[string]any{
			// Out of order on purpose.
			{"index": 1, "english": "ingredients", "grammar_note": nil, "typo_correction": "Ingredienser", "cloze_word": nil,
				"example": map[string]any{"swedish": "Alla ingredienser finns i kylskåpet nu.", "english": "All the ingredients are in the fridge now.", "target_word": "ingredienser"}},
			{"index": 0, "english": "convenient, practical", "grammar_note": "adverb form of praktisk", "typo_correction": nil, "cloze_word": nil,
				"example": map[string]any{"swedish": "Det är praktiskt att ha en plan.", "english": "It is practical to have a plan.", "target_word": "praktiskt"}},
		}
	}}
	c, _ := newFake(t, f)

	res, err := c.Enrich(context.Background(), []model.ParsedEntry{
		{Kind: model.KindWord, SwedishRaw: "Praktiskt"},
		{Kind: model.KindWord, SwedishRaw: "Ingrendienser", English: "ingredients"},
	})
	if err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(res.Entries))
	}
	if res.Entries[0].SourceIndex != 0 || res.Entries[0].English != "convenient, practical" {
		t.Errorf("entry 0 = %+v", res.Entries[0])
	}
	if res.Entries[0].GrammarNote == nil || *res.Entries[0].GrammarNote != "adverb form of praktisk" {
		t.Errorf("entry 0 grammar_note = %v", res.Entries[0].GrammarNote)
	}
	if res.Entries[1].TypoCorrection == nil || *res.Entries[1].TypoCorrection != "Ingredienser" {
		t.Errorf("entry 1 typo_correction = %v", res.Entries[1].TypoCorrection)
	}
	if len(res.ExampleSentences) != 2 || res.ExampleSentences[0].SourceIndex != 0 || res.ExampleSentences[0].TargetWord != "praktiskt" {
		t.Errorf("example_sentences = %+v", res.ExampleSentences)
	}
	if len(f.enrichIn) != 1 {
		t.Errorf("enricher calls = %d, want 1 (no repair needed)", len(f.enrichIn))
	}
	if got := f.enrichIn[0][1].NotesEnglish; got != "ingredients" {
		t.Errorf("notes_english not passed through: %q", got)
	}
}

func TestEnrich_SentenceUntranslatedSentAsSentence(t *testing.T) {
	f := &fakeLLM{enricher: goodEnrich}
	c, _ := newFake(t, f)
	res, err := c.Enrich(context.Background(), []model.ParsedEntry{
		{Kind: model.KindSentenceUntranslated, SwedishRaw: "Hur är läget?"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.enrichIn[0][0].Kind != "sentence" {
		t.Errorf("kind sent = %q", f.enrichIn[0][0].Kind)
	}
	if c := res.Entries[0].SuggestedClozeWord; c == nil || *c != "läget" {
		t.Errorf("cloze = %v", c)
	}
	if len(res.ExampleSentences) != 0 {
		t.Errorf("sentences get no example: %+v", res.ExampleSentences)
	}
}

func TestParseAndEnrich_RepairsOnlyFailingItems(t *testing.T) {
	f := &fakeLLM{
		extractor: func(agenttest.Request) any {
			return agenttest.JSON("ext", map[string]any{"items": []map[string]any{
				{"swedish": "Att leta efter", "kind": "verb", "notes_english": "to look for", "context": nil},
				{"swedish": "lediga jobb", "kind": "phrase", "notes_english": nil, "context": nil},
			}})
		},
	}
	f.enricher = func(items []enrichInput) []map[string]any {
		out := goodEnrich(items)
		for i, in := range items {
			if in.Swedish == "lediga jobb" && len(in.Problems) == 0 {
				// First answer: Swedish left in english + target word not in example.
				out[i]["english"] = "lediga jobb"
				out[i]["example"] = map[string]any{"swedish": "Det finns många lediga jobb just nu.", "english": "There are many vacancies right now.", "target_word": "ledig"}
			} else if in.Swedish == "lediga jobb" {
				out[i]["english"] = "job vacancies"
				out[i]["example"] = map[string]any{"swedish": "Det finns många lediga jobb just nu.", "english": "There are many vacancies right now.", "target_word": "lediga"}
			}
		}
		return out
	}
	c, _ := newFake(t, f)

	res, err := c.ParseAndEnrich(context.Background(), "leta efter = to look for\nlediga jobb")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(f.enrichIn) != 2 {
		t.Fatalf("enricher calls = %d, want 2 (first + repair)", len(f.enrichIn))
	}
	repair := f.enrichIn[1]
	if len(repair) != 1 || repair[0].Swedish != "lediga jobb" || len(repair[0].Problems) != 2 {
		t.Errorf("repair batch = %+v", repair)
	}
	if res.Entries[1].English != "job vacancies" {
		t.Errorf("repaired english = %q", res.Entries[1].English)
	}
	if len(res.ExampleSentences) != 2 || res.ExampleSentences[1].TargetWord != "lediga" {
		t.Errorf("examples = %+v", res.ExampleSentences)
	}
	if res.ExampleSentences[0].SourceIndex != 0 || res.ExampleSentences[1].SourceIndex != 1 {
		t.Errorf("example parents = %+v", res.ExampleSentences)
	}
}

func TestParseAndEnrich_RepairStillFailingFallsBack(t *testing.T) {
	f := &fakeLLM{
		extractor: func(agenttest.Request) any {
			return agenttest.JSON("ext", map[string]any{"items": []map[string]any{
				{"swedish": "utmattad", "kind": "word", "notes_english": "exhausted", "context": nil},
			}})
		},
		enricher: func(items []enrichInput) []map[string]any {
			return []map[string]any{{"index": items[0].Index, "english": "utmattad", "grammar_note": "adjective", "typo_correction": nil, "cloze_word": nil,
				"example": map[string]any{"swedish": "utmattad", "english": "exhausted", "target_word": "utmattad"}}}
		},
	}
	c, _ := newFake(t, f)
	res, err := c.ParseAndEnrich(context.Background(), "utmattad = exhausted")
	if err != nil {
		t.Fatal(err)
	}
	if res.Entries[0].English != "exhausted" {
		t.Errorf("english should fall back to notes: %q", res.Entries[0].English)
	}
	if len(res.ExampleSentences) != 0 {
		t.Errorf("invalid example should be dropped: %+v", res.ExampleSentences)
	}
	if g := res.Entries[0].GrammarNote; g == nil || *g != "adjective" {
		t.Errorf("grammar note lost: %v", g)
	}
}

func TestParseAndEnrich_ChunksMergedAndDeduped(t *testing.T) {
	var mu sync.Mutex
	extractCalls := 0
	f := &fakeLLM{
		extractor: func(r agenttest.Request) any {
			mu.Lock()
			extractCalls++
			mu.Unlock()
			items := []map[string]any{
				{"swedish": "Att leta efter", "kind": "verb", "notes_english": nil, "context": nil},
			}
			if strings.Contains(r.UserText(), "CHUNK2") {
				items = append(items,
					map[string]any{"swedish": "att leta efter", "kind": "verb", "notes_english": "to look for", "context": nil},
					map[string]any{"swedish": "Hur brukar du göra rent praktiskt när du letar efter lediga jobb på nätet?", "kind": "sentence", "notes_english": nil, "context": nil},
				)
			}
			return agenttest.JSON("ext", map[string]any{"items": items})
		},
		enricher: goodEnrich,
	}
	c, _ := newFake(t, f)

	raw := strings.Repeat("x = y\n", 700) + "CHUNK2\n" // > importChunkChars
	res, err := c.ParseAndEnrich(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if extractCalls < 2 {
		t.Errorf("extract calls = %d, want one per chunk", extractCalls)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("entries = %+v, want 1 (dupes merged, long sentence dropped)", res.Entries)
	}
	if got := f.enrichIn[0][0].NotesEnglish; got != "to look for" {
		t.Errorf("merged notes_english = %q", got)
	}
}

func TestParseAndEnrichFile_SendsMultimodalParts(t *testing.T) {
	for _, tc := range []struct{ mime, part string }{
		{"image/png", "input_image"},
		{"application/pdf", "input_file"},
	} {
		f := &fakeLLM{
			extractor: func(agenttest.Request) any {
				return agenttest.JSON("ext", map[string]any{"items": []map[string]any{}})
			},
			enricher: goodEnrich,
		}
		c, srv := newFake(t, f)
		res, err := c.ParseAndEnrichFile(context.Background(), []byte("fake"), tc.mime)
		if err != nil {
			t.Fatalf("%s: %v", tc.mime, err)
		}
		if len(res.Entries) != 0 || len(f.enrichIn) != 0 {
			t.Errorf("%s: nothing extracted should mean no enricher call", tc.mime)
		}
		content := srv.Requests()[0].Input()[0].(map[string]any)["content"].([]any)
		if typ := content[1].(map[string]any)["type"]; typ != tc.part {
			t.Errorf("%s: part type = %v, want %s", tc.mime, typ, tc.part)
		}
	}
}

func TestEnrich_MissingKey(t *testing.T) {
	_, err := NewClient(context.Background(), "", "gpt-5-mini", Options{})
	if err == nil {
		t.Errorf("expected error for empty API key")
	}
}

func TestSanitize(t *testing.T) {
	in := enrichInput{Kind: "sentence", Swedish: "Hur är läget?"}
	it := enrichedItem{ClozeWord: ptr("läget?"), TypoCorrection: ptr("hur är läget?"), Example: &Example{}}
	sanitize(in, &it)
	if it.ClozeWord == nil || *it.ClozeWord != "läget" {
		t.Errorf("cloze = %v", it.ClozeWord)
	}
	if it.TypoCorrection != nil || it.Example != nil {
		t.Errorf("no-op typo / sentence example not cleared: %+v", it)
	}
	it = enrichedItem{ClozeWord: ptr("är")}
	sanitize(in, &it)
	if it.ClozeWord != nil {
		t.Errorf("stopword cloze kept")
	}
	it = enrichedItem{ClozeWord: ptr("jobb")}
	sanitize(enrichInput{Kind: "word", Swedish: "jobb"}, &it)
	if it.ClozeWord != nil {
		t.Errorf("cloze on word kind kept")
	}
}
