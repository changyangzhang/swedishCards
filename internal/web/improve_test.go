package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"swedishCards/internal/agent/agenttest"
	"swedishCards/internal/config"
	"swedishCards/internal/llm"
	"swedishCards/internal/model"
	"swedishCards/internal/store"
)

// newImproveServer builds a Server over a temp SQLite DB with one word card
// ("Att leta efter" = "to search") that has a grammar note and one review.
func newImproveServer(t *testing.T, lc *llm.Client) (*Server, *store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r, err := NewRenderer()
	if err != nil {
		t.Fatalf("renderer: %v", err)
	}

	note, err := st.InsertNote(ctx, "leta efter = to search", nil)
	if err != nil {
		t.Fatal(err)
	}
	ent, err := st.InsertEntry(ctx, note.NoteID, model.ParsedEntry{
		Kind: model.KindVerb, Swedish: "leta efter", SwedishRaw: "Att leta efter", English: "to search",
	})
	if err != nil {
		t.Fatal(err)
	}
	gn := "regular verb: letar, letade, letat"
	if err := st.UpdateEntryEnrichment(ctx, store.EnrichEntryUpdate{EntryID: ent.EntryID, GrammarNote: &gn, EnrichedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	card, err := st.InsertCard(ctx, ent.EntryID, model.CardTypeFlashSvEn, "Att leta efter", "to search", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.ApplyReview(ctx, card.CardID, 4, 0, 1, 2.5, 2.6, 1, 0, now.Add(24*time.Hour), now); err != nil {
		t.Fatal(err)
	}
	return NewServer(config.Config{}, st, r, lc), st, card.CardID
}

func postForm(t *testing.T, s *Server, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func TestApplyImprovement_KeepsSRSAndUnacceptedFields(t *testing.T) {
	s, st, cardID := newImproveServer(t, nil)
	ctx := context.Background()
	before, _ := st.GetReviewCard(ctx, cardID)
	reviewsBefore, _ := st.ReviewedTodayCount(ctx)

	en := "to look for, to search for"
	err := s.applyImprovement(ctx, cardID, acceptedImprovement{
		English: &en,
		Example: &llm.Example{Swedish: "Jag letar efter mina nycklar hela tiden.", English: "I am always looking for my keys.", TargetWord: "letar"},
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}

	after, _ := st.GetReviewCard(ctx, cardID)
	if after.Back != en || after.Front != before.Front {
		t.Errorf("card content = %q / %q", after.Front, after.Back)
	}
	if after.EaseFactor != before.EaseFactor || after.IntervalDays != before.IntervalDays ||
		after.Repetitions != before.Repetitions || !after.DueAt.Equal(before.DueAt) || after.Lapses != before.Lapses {
		t.Errorf("SRS state changed: before %+v after %+v", before, after)
	}
	if n, _ := st.ReviewedTodayCount(ctx); n != reviewsBefore {
		t.Errorf("reviews today %d -> %d", reviewsBefore, n)
	}
	entry, _ := st.GetEntryByCardID(ctx, cardID)
	if entry.English != en {
		t.Errorf("entry english = %q", entry.English)
	}
	if entry.GrammarNote == nil || *entry.GrammarNote != "regular verb: letar, letade, letat" {
		t.Errorf("unaccepted grammar note was clobbered: %v", entry.GrammarNote)
	}
	exs, _ := st.ListExampleSentencesForEntry(ctx, entry.ID)
	if len(exs) != 1 || exs[0].TargetWord != "letar" {
		t.Errorf("examples = %+v", exs)
	}
}

func TestApplyImprovement_RejectsInvalid(t *testing.T) {
	s, st, cardID := newImproveServer(t, nil)
	ctx := context.Background()
	sv := "att leta efter"
	if err := s.applyImprovement(ctx, cardID, acceptedImprovement{English: &sv}); err == nil {
		t.Error("Swedish 'translation' accepted")
	}
	err := s.applyImprovement(ctx, cardID, acceptedImprovement{
		Example: &llm.Example{Swedish: "Jag letar efter mina nycklar hela tiden.", English: "I look for my keys.", TargetWord: "söker"},
	})
	if err == nil {
		t.Error("example with missing target word accepted")
	}
	card, _ := st.GetReviewCard(ctx, cardID)
	if card.Back != "to search" {
		t.Errorf("invalid input still wrote: %q", card.Back)
	}
}

func TestImproveAccept_ReviewRerendersSameCard(t *testing.T) {
	s, _, cardID := newImproveServer(t, nil)
	rec := postForm(t, s, "/cards/1/improve/accept", url.Values{
		"from": {"review"}, "accept_english": {"on"}, "english": {"to look for"},
	})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "template error") {
		t.Fatalf("status %d body %s", rec.Code, body)
	}
	if rec.Header().Get("HX-Retarget") != "#card-area" {
		t.Errorf("review success should retarget #card-area, got %q", rec.Header().Get("HX-Retarget"))
	}
	if !strings.Contains(body, `id="card-area"`) || !strings.Contains(body, "✨ Card improved") {
		t.Errorf("expected card-area with notice, got %s", body)
	}
	if !strings.Contains(body, `hx-post="/review/1"`) || cardID != 1 {
		t.Errorf("card-area is not for the same card: %s", body)
	}
}

func TestImproveAccept_EditRedirectsAndLastConfirms(t *testing.T) {
	s, _, _ := newImproveServer(t, nil)
	rec := postForm(t, s, "/cards/1/improve/accept", url.Values{"from": {"edit"}, "accept_english": {"on"}, "english": {"to look for"}})
	if got := rec.Header().Get("HX-Redirect"); got != "/cards/1/edit" {
		t.Errorf("HX-Redirect = %q", got)
	}
	rec = postForm(t, s, "/cards/1/improve/accept", url.Values{"from": {"last"}, "accept_english": {"on"}, "english": {"to seek"}})
	if !strings.Contains(rec.Body.String(), "✓ Saved") {
		t.Errorf("last: %s", rec.Body.String())
	}
	// A validation error from the review page stays in the panel (no retarget).
	rec = postForm(t, s, "/cards/1/improve/accept", url.Values{"from": {"review"}, "accept_english": {"on"}, "english": {"att söka"}})
	if rec.Header().Get("HX-Retarget") != "" || !strings.Contains(rec.Body.String(), "Could not save") {
		t.Errorf("review error: headers %v body %s", rec.Header(), rec.Body.String())
	}
}

func TestImprove_RunsAgentWithDeckTools(t *testing.T) {
	var turn atomic.Int32
	srv := agenttest.New(t, func(r agenttest.Request) any {
		if r.SchemaName() != "improver" {
			t.Errorf("schema = %q", r.SchemaName())
		}
		switch turn.Add(1) {
		case 1:
			return agenttest.Call("r1", "c1", "search_deck", `{"query":"leta"}`)
		case 2:
			return agenttest.Call("r2", "c2", "check_example", `{"swedish":"Vi letar efter en ny lägenhet i stan.","english":"We are looking for a new flat in town.","target_word":"letar"}`)
		}
		return agenttest.JSON("r3", map[string]any{
			"english":      "to look for, to search for",
			"grammar_note": nil,
			"example":      map[string]any{"swedish": "Vi letar efter en ny lägenhet i stan.", "english": "We are looking for a new flat in town.", "target_word": "letar"},
			"duplicates":   []any{map[string]any{"entry_id": 999, "swedish": "made up"}},
			"summary":      "Broadened the translation and added an example.",
		})
	})
	lc, err := llm.NewClient(context.Background(), "k", "m", llm.Options{RequestOptions: srv.Options()})
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := newImproveServer(t, lc)

	for _, from := range []string{"edit", "review", "last"} {
		turn.Store(0)
		rec := postForm(t, s, "/cards/1/improve?from="+from, nil)
		body := rec.Body.String()
		if strings.Contains(body, "template error") {
			t.Fatalf("%s: %s", from, body)
		}
		for _, want := range []string{
			"Broadened the translation",
			`value="to look for, to search for"`,
			"now: to search",
			`name="example_target" value="letar"`,
			`name="from" value="` + from + `"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: panel missing %q", from, want)
			}
		}
		if strings.Contains(body, "made up") {
			t.Errorf("%s: duplicate not seen via tools should be dropped", from)
		}
	}

	// The tool results went back to the model.
	reqs := srv.Requests()
	out := reqs[1].Input()[0].(map[string]any)["output"].(string)
	if !strings.Contains(out, `"entries"`) {
		t.Errorf("search_deck output = %s", out)
	}
	if out := reqs[2].Input()[0].(map[string]any)["output"].(string); !strings.Contains(out, `"ok":true`) {
		t.Errorf("check_example output = %s", out)
	}
}

func TestImprove_DisabledWithoutLLM(t *testing.T) {
	s, _, _ := newImproveServer(t, nil)
	rec := postForm(t, s, "/cards/1/improve?from=edit", nil)
	if !strings.Contains(rec.Body.String(), "AI is disabled") {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestRender_ImproveButtons(t *testing.T) {
	r, err := NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	r.RenderPartial(rec, "review", "card-area", quizData{
		AIEnabled: true,
		Card:      &quizCard{ID: 7, Mode: ModeMCTranslate, Front: "hej", Correct: "hi", Choices: []string{"hi"}},
		Last:      &lastResult{CardID: 6, Front: "a", Correct: "b", WasCorrect: true},
	})
	body := rec.Body.String()
	for _, want := range []string{
		`hx-post="/cards/7/improve?from=review"`, `id="improve-slot-review"`,
		`hx-post="/cards/6/improve?from=last"`, `id="improve-slot-last"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("review card-area missing %q", want)
		}
	}
	rec = httptest.NewRecorder()
	r.RenderPartial(rec, "review", "card-area", quizData{Card: &quizCard{ID: 7, Mode: ModeMCTranslate}})
	if strings.Contains(rec.Body.String(), "/improve") {
		t.Errorf("improve button shown with AI disabled")
	}
	rec = httptest.NewRecorder()
	r.Render(rec, "card_edit", cardEditData{Card: &store.ReviewCard{ID: 3}, AIEnabled: true})
	if !strings.Contains(rec.Body.String(), `hx-post="/cards/3/improve?from=edit"`) {
		t.Errorf("edit page missing improve button")
	}
}
