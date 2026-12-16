package web

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"swedishCards/internal/llm"
)

// Answer practice: the user pastes interview-style questions, the answerer
// agent writes B1 spoken answers that reuse as many of their deck words as it
// can (weakest cards first). Nothing is saved.

const (
	maxQuestions     = 10
	vocabPerQuestion = 25
	maxVocab         = 150
)

type answersData struct {
	Raw       string
	LLMOff    bool
	Error     string
	Answers   []llm.Answer
	PoolSize  int
	UsedCount int // distinct pool words used across all answers
}

func (s *Server) handleAnswersGet(w http.ResponseWriter, _ *http.Request) {
	s.renderer.Render(w, "answers", answersData{LLMOff: s.llm == nil})
}

func (s *Server) handleAnswersPost(w http.ResponseWriter, r *http.Request) {
	data := answersData{Raw: r.FormValue("questions"), LLMOff: s.llm == nil}
	if data.LLMOff {
		s.renderer.Render(w, "answers", data)
		return
	}
	qs := parseQuestions(data.Raw)
	if len(qs) == 0 {
		data.Error = "Paste at least one question, one per line."
		s.renderer.Render(w, "answers", data)
		return
	}
	if len(qs) > maxQuestions {
		qs = qs[:maxQuestions]
		data.Error = "Only the first 10 questions were answered."
	}

	pool, err := s.vocabPool(r.Context(), len(qs))
	if err != nil {
		slog.Error("answers: load vocab", "err", err)
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()
	answers, err := s.llm.AnswerQuestions(ctx, qs, pool)
	if err != nil {
		slog.Warn("answers", "err", err)
		data.Error = "The AI couldn't answer right now: " + err.Error()
		s.renderer.Render(w, "answers", data)
		return
	}
	data.Answers, data.PoolSize = answers, len(pool)
	seen := map[int64]bool{}
	for _, a := range answers {
		for _, u := range a.Used {
			seen[u.ID] = true
		}
	}
	data.UsedCount = len(seen)
	s.renderer.Render(w, "answers", data)
}

// vocabPool picks the words offered to the answerer: the weakest ones in the
// deck, scaled with the number of questions.
func (s *Server) vocabPool(ctx context.Context, nQuestions int) ([]llm.VocabItem, error) {
	rows, err := s.store.ListVocab(ctx, min(nQuestions*vocabPerQuestion, maxVocab))
	if err != nil {
		return nil, err
	}
	out := make([]llm.VocabItem, len(rows))
	for i, e := range rows {
		out[i] = llm.VocabItem{ID: e.ID, Swedish: e.SwedishRaw, English: e.English}
	}
	return out, nil
}

var listMarker = regexp.MustCompile(`^\s*(?:\d+[.)]|[-*•])\s*`)

// parseQuestions splits pasted text into one question per non-empty line,
// dropping list numbering/bullets.
func parseQuestions(raw string) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if q := strings.TrimSpace(listMarker.ReplaceAllString(line, "")); q != "" {
			out = append(out, q)
		}
	}
	return out
}
