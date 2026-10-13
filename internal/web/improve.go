package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"swedishCards/internal/llm"
	"swedishCards/internal/store"
)

// Card improver: "✨ Improve" on the card edit page and the review page runs
// the improver agent and shows its suggestions in a panel; the user picks
// what to apply. Applying never touches SRS state — improving isn't a review.

// deckAdapter exposes the store to the improver agent's tools.
type deckAdapter struct{ st *store.Store }

func (d deckAdapter) Search(ctx context.Context, q string, excludeEntryID int64, limit int) ([]llm.DeckEntry, error) {
	rows, err := d.st.SearchEntries(ctx, q, excludeEntryID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]llm.DeckEntry, len(rows))
	for i, e := range rows {
		out[i] = deckEntry(e)
	}
	return out, nil
}

func (d deckAdapter) Entry(ctx context.Context, id int64) (*llm.DeckEntry, error) {
	e, err := d.st.GetEntryByID(ctx, id)
	if err != nil || e == nil {
		return nil, err
	}
	return d.withExamples(ctx, *e)
}

// withExamples converts e and attaches its example sentences.
func (d deckAdapter) withExamples(ctx context.Context, e store.EntryRow) (*llm.DeckEntry, error) {
	exs, err := d.st.ListExampleSentencesForEntry(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	de := deckEntry(e)
	for _, ex := range exs {
		de.Examples = append(de.Examples, llm.Example{Swedish: ex.Swedish, English: ex.English, TargetWord: ex.TargetWord})
	}
	return &de, nil
}

func deckEntry(e store.EntryRow) llm.DeckEntry {
	de := llm.DeckEntry{ID: e.ID, Kind: llm.PromptKind(e.Kind), Swedish: e.SwedishRaw, English: e.English}
	if e.GrammarNote != nil {
		de.GrammarNote = *e.GrammarNote
	}
	return de
}

// loadCardContext gathers the card, its entry and the entry's examples.
// Returns (nil, nil) when the card doesn't exist.
func (s *Server) loadCardContext(ctx context.Context, cardID int64) (*llm.CardContext, error) {
	card, err := s.store.GetReviewCard(ctx, cardID)
	if err != nil || card == nil {
		return nil, err
	}
	entry, err := s.store.GetEntryByCardID(ctx, cardID)
	if err != nil || entry == nil {
		return nil, err
	}
	de, err := deckAdapter{s.store}.withExamples(ctx, *entry)
	if err != nil {
		return nil, err
	}
	return &llm.CardContext{Front: card.Front, Back: card.Back, Entry: *de}, nil
}

// improvePanel is the data for the "improve-panel" partial.
type improvePanel struct {
	CardID             int64
	From               string // "edit" | "review" (current question) | "last" (result ribbon)
	CurrentEnglish     string
	CurrentGrammarNote string
	S                  *llm.Suggestion
	Error              string
	Saved              bool
}

func improveFrom(r *http.Request) string {
	switch f := r.FormValue("from"); f {
	case "edit", "review", "last":
		return f
	}
	return "review"
}

// renderImprovePanel renders the panel partial from whichever page asked.
func (s *Server) renderImprovePanel(w http.ResponseWriter, p improvePanel) {
	page := "review"
	if p.From == "edit" {
		page = "card_edit"
	}
	s.renderer.RenderPartial(w, page, "improve-panel", p)
}

// handleImprove runs the improver agent and renders its suggestions.
func (s *Server) handleImprove(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	p := improvePanel{CardID: id, From: improveFrom(r)}
	if s.llm == nil {
		p.Error = "AI is disabled — set OPENAI_API_KEY to use the card improver."
		s.renderImprovePanel(w, p)
		return
	}
	cc, err := s.loadCardContext(r.Context(), id)
	if err != nil {
		slog.Error("improve: load card", "err", err, "card_id", id)
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	if cc == nil {
		http.NotFound(w, r)
		return
	}
	p.CurrentEnglish = cc.Back
	p.CurrentGrammarNote = cc.Entry.GrammarNote

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	sug, err := s.llm.Improve(ctx, deckAdapter{s.store}, cc)
	if err != nil {
		slog.Warn("improve", "err", err, "card_id", id)
		p.Error = "The AI couldn't improve this card right now: " + err.Error()
	}
	p.S = sug
	s.renderImprovePanel(w, p)
}

// handleImproveAccept applies the suggestions the user ticked, then responds
// according to where the panel lives (see improvePanel.From).
func (s *Server) handleImproveAccept(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	from := improveFrom(r)
	acc := acceptedImprovement{
		English:     formOpt(r, "accept_english", "english"),
		GrammarNote: formOpt(r, "accept_grammar", "grammar_note"),
	}
	if r.FormValue("accept_example") != "" {
		acc.Example = &llm.Example{
			Swedish:    strings.TrimSpace(r.FormValue("example_swedish")),
			English:    strings.TrimSpace(r.FormValue("example_english")),
			TargetWord: strings.TrimSpace(r.FormValue("example_target")),
		}
	}

	if err := s.applyImprovement(ctx, id, acc); err != nil {
		var ue userError
		if !errors.As(err, &ue) {
			slog.Error("apply improvement", "err", err, "card_id", id)
		}
		// Re-show the panel with what the user submitted so they can fix it.
		p := improvePanel{CardID: id, From: from, Error: "Could not save: " + err.Error(),
			S: &llm.Suggestion{English: acc.English, GrammarNote: acc.GrammarNote, Example: acc.Example}}
		if cc, _ := s.loadCardContext(ctx, id); cc != nil {
			p.CurrentEnglish, p.CurrentGrammarNote = cc.Back, cc.Entry.GrammarNote
		}
		s.renderImprovePanel(w, p)
		return
	}

	switch from {
	case "edit":
		w.Header().Set("HX-Redirect", fmt.Sprintf("/cards/%d/edit", id))
		w.WriteHeader(http.StatusOK)
	case "review":
		// Re-render the same (still unanswered) card with the new content.
		card, err := s.store.GetReviewCard(ctx, id)
		if err != nil {
			http.Error(w, "store error", http.StatusInternalServerError)
			return
		}
		q, err := s.prepareQuizCard(ctx, card)
		if err != nil {
			slog.Error("prepare improved card", "err", err)
			http.Error(w, "store error", http.StatusInternalServerError)
			return
		}
		data := s.newQuizData(ctx, q, nil)
		data.Notice = "✨ Card improved"
		// The accept form targets its own panel; on success swap the whole
		// card area instead.
		w.Header().Set("HX-Retarget", "#card-area")
		w.Header().Set("HX-Reswap", "outerHTML")
		s.renderer.RenderPartial(w, "review", "card-area", data)
	default: // "last": the card was already graded; just confirm.
		s.renderImprovePanel(w, improvePanel{CardID: id, From: from, Saved: true})
	}
}

// formOpt returns the trimmed value of field when its checkbox is ticked.
func formOpt(r *http.Request, checkbox, field string) *string {
	if r.FormValue(checkbox) == "" {
		return nil
	}
	v := strings.TrimSpace(r.FormValue(field))
	if v == "" {
		return nil
	}
	return &v
}

// acceptedImprovement is what the user chose to apply (nil = keep).
type acceptedImprovement struct {
	English     *string
	GrammarNote *string
	Example     *llm.Example
}

// userError is a validation failure worth showing to the user verbatim.
type userError string

func (e userError) Error() string { return string(e) }

// applyImprovement validates and persists accepted suggestions. It only
// rewrites content (card back, entry enrichment, a new example sentence) —
// never ease/interval/due/reviews, so the SRS schedule is unaffected.
func (s *Server) applyImprovement(ctx context.Context, cardID int64, acc acceptedImprovement) error {
	card, err := s.store.GetReviewCard(ctx, cardID)
	if err != nil {
		return err
	}
	entry, err := s.store.GetEntryByCardID(ctx, cardID)
	if err != nil {
		return err
	}
	if card == nil || entry == nil {
		return userError("card not found")
	}

	// Validate everything before writing anything.
	if acc.English != nil && !llm.ValidEnglish(entry.SwedishRaw, *acc.English) {
		return userError("the translation must be in English")
	}
	if acc.Example != nil {
		if ps := llm.ExampleProblems(entry.SwedishRaw, acc.Example); len(ps) > 0 {
			return userError("example: " + strings.Join(ps, "; "))
		}
	}

	now := time.Now().UTC()
	if acc.English != nil && *acc.English != card.Back {
		if err := s.store.UpdateCard(ctx, card.ID, card.Front, *acc.English, card.ClozeAnswer); err != nil {
			return fmt.Errorf("update card: %w", err)
		}
	}
	if acc.English != nil || acc.GrammarNote != nil {
		if err := s.store.UpdateEntryContent(ctx, entry.ID, acc.English, acc.GrammarNote); err != nil {
			return err
		}
	}
	if acc.Example != nil {
		if _, _, err := s.store.InsertExampleSentence(ctx, entry.NoteID, entry.ID,
			acc.Example.Swedish, acc.Example.English, acc.Example.TargetWord, now); err != nil {
			return err
		}
	}
	return nil
}
