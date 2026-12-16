package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"swedishCards/internal/agent"
)

// Question answerer workflow: given interview-style questions and a pool of
// the learner's vocabulary, write B1-level spoken answers that reuse as many
// pool words as possible, so the learner practises the words they want to
// remember. Which words were really used is decided in Go, not by the model.

// VocabItem is a deck word offered to the answerer.
type VocabItem struct {
	ID      int64  `json:"id"`
	Swedish string `json:"swedish"` // as written, e.g. "Att leta efter"
	English string `json:"english"`
}

// Answer is the model's answer to one question.
type Answer struct {
	Question string
	Swedish  string
	English  string
	Used     []VocabItem // pool words that actually occur in Swedish (verified in Go)
}

const answererInstructions = `You help a Swedish learner practise speaking. You get JSON: "questions" (numbered) and "vocabulary" (the learner's own words and phrases, each with an id).

Write a spoken-style Swedish answer to EVERY question, at CEFR B1 level:
- 2-4 short, natural sentences per answer, the way a person really talks in conversation. Everyday grammar: present, past and perfect tense, "för att", "eftersom", "men", "när"; no rare constructions or literary words.
- The answer must actually answer the question, in the first person, and be sensible and coherent. Invent plausible personal details.
- Use as many words from "vocabulary" as you naturally can, but ONLY where they truly fit. Never force a word into a sentence that becomes strange or ungrammatical. Inflect words as Swedish grammar needs (verbs: drop "Att" and conjugate; nouns: plural/definite as needed). Phrases may be used with their own inflection, e.g. "Att leta efter" -> "letar efter".
- Spread the vocabulary across the answers: try to use each word at most once in total, and use many different words overall.
- All words that are NOT in the vocabulary must be common B1 words the learner already knows.
- "english" is a natural English translation of the answer (ENGLISH ONLY).
- "used_ids": the ids of the vocabulary items you used in that answer.

Return one answer per question, echoing its index. Use modern standard Swedish (rikssvenska).
`

var answererSchema = agent.Obj(map[string]any{
	"answers": agent.Arr(agent.Obj(map[string]any{
		"index":    agent.Int,
		"swedish":  agent.Str,
		"english":  agent.Str,
		"used_ids": agent.Arr(agent.Int),
	})),
})

// AnswerQuestions writes an answer for each question using vocab. The result
// has one Answer per question, in order.
func (c *Client) AnswerQuestions(ctx context.Context, questions []string, vocab []VocabItem) ([]Answer, error) {
	if len(questions) == 0 {
		return nil, nil
	}
	type q struct {
		Index    int    `json:"index"`
		Question string `json:"question"`
	}
	qs := make([]q, len(questions))
	for i, text := range questions {
		qs[i] = q{Index: i, Question: text}
	}
	payload, err := json.Marshal(map[string]any{"questions": qs, "vocabulary": vocab})
	if err != nil {
		return nil, err
	}
	a := &agent.Agent{
		Name:         "answerer",
		Instructions: answererInstructions,
		MaxTokens:    maxEnrichTokens,
		Schema:       answererSchema,
	}
	out, err := agent.RunJSON[struct {
		Answers []struct {
			Index   int    `json:"index"`
			Swedish string `json:"swedish"`
			English string `json:"english"`
		} `json:"answers"`
	}](ctx, c.run, a, agent.UserText(string(payload)))
	if err != nil {
		return nil, fmt.Errorf("answer questions: %w", err)
	}

	res := make([]Answer, len(questions))
	for i, text := range questions {
		res[i].Question = text
	}
	for _, o := range out.Answers {
		if o.Index < 0 || o.Index >= len(res) {
			continue
		}
		res[o.Index].Swedish = strings.TrimSpace(o.Swedish)
		res[o.Index].English = strings.TrimSpace(o.English)
		res[o.Index].Used = UsedVocab(res[o.Index].Swedish, vocab)
	}
	for _, r := range res {
		if r.Swedish == "" {
			return nil, fmt.Errorf("answer questions: no answer for %q", r.Question)
		}
	}
	return res, nil
}

// UsedVocab returns the vocab items that occur in text. It checks the text
// itself rather than trusting the model's claim.
func UsedVocab(text string, vocab []VocabItem) []VocabItem {
	var used []VocabItem
	for _, v := range vocab {
		if mentionsWord(text, v.Swedish) {
			used = append(used, v)
		}
	}
	return used
}

// mentionsWord reports whether text uses the vocabulary item, allowing for
// inflection: a leading "Att " is ignored, a multi-word item must appear with
// each word matching a consecutive token's stem, and a single word matches any
// token that starts with its stem (the word minus its last letter when it is
// long enough, e.g. "leta" matches "letar", "letade").
func mentionsWord(text, item string) bool {
	words := normTokens(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(item)), "att "))
	toks := normTokens(text)
	if len(words) == 0 || len(toks) < len(words) {
		return false
	}
	for i := 0; i+len(words) <= len(toks); i++ {
		ok := true
		for j, w := range words {
			if !sameStem(toks[i+j], w) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func sameStem(tok, word string) bool {
	if tok == word {
		return true
	}
	if isStopword(word) {
		return false
	}
	if utf8.RuneCountInString(word) < 4 {
		// Short verbs ("ta", "gå") inflect by suffix: tar, tog is irregular and
		// missed, but the regular endings are covered.
		for _, suf := range []string{"r", "t", "de"} {
			if tok == word+suf {
				return true
			}
		}
		return false
	}
	_, size := utf8.DecodeLastRuneInString(word)
	return strings.HasPrefix(tok, word[:len(word)-size])
}
