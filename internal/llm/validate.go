package llm

import (
	"slices"
	"strings"
	"unicode/utf8"

	"swedishCards/internal/parser"
)

// Deterministic QA for agent output. Everything here is cheap Go — only items
// that fail get sent back to the enricher for a repair round.

// swedishMarkers are high-frequency Swedish function words that (unlike "i",
// "om", "man", "en", …) are NOT also English words, so seeing one inside an
// "english" value is a reliable sign the model echoed Swedish instead of
// translating. Kept deliberately small and unambiguous.
var swedishMarkers = map[string]bool{
	"och": true, "att": true, "är": true, "jag": true, "det": true,
	"för": true, "på": true, "med": true, "inte": true, "han": true,
	"hon": true, "vi": true, "de": true, "den": true, "ett": true,
	"som": true, "när": true, "vad": true, "hur": true, "så": true,
	"till": true, "eller": true, "har": true, "kan": true, "ska": true,
}

// needsTranslation reports whether an "english" value is missing or is actually
// Swedish. The model occasionally leaves it blank or echoes the Swedish text,
// which would show up as a missing or Swedish "translation" on the card.
func needsTranslation(swedish, english string) bool {
	e := strings.TrimSpace(english)
	if e == "" {
		return true
	}
	if strings.EqualFold(e, strings.TrimSpace(swedish)) {
		return true
	}
	if strings.ContainsAny(e, "åäöÅÄÖ") {
		return true
	}
	for _, w := range strings.Fields(strings.ToLower(e)) {
		if swedishMarkers[cleanToken(w)] {
			return true
		}
	}
	return false
}

// cleanToken strips surrounding punctuation from a whitespace-split token.
func cleanToken(w string) string {
	return strings.Trim(w, ".,!?;:\"'()«»–—…")
}

// containsWord reports whether word — a single token or a multi-word phrase
// like "ta itu med" — occurs as whole consecutive tokens in sentence
// (case-insensitive, surrounding punctuation ignored).
func containsWord(sentence, word string) bool {
	want := normTokens(word)
	if len(want) == 0 {
		return false
	}
	toks := normTokens(sentence)
	for i := 0; i+len(want) <= len(toks); i++ {
		if slices.Equal(toks[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

func normTokens(s string) []string {
	var out []string
	for _, tok := range strings.Fields(s) {
		if t := strings.ToLower(cleanToken(tok)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func isStopword(word string) bool {
	return parser.SwedishStopwords[strings.ToLower(cleanToken(word))]
}

func wordCount(s string) int { return len(strings.Fields(s)) }

// Limits for what counts as a drillable item / usable example.
const (
	maxItemRunes        = 60
	maxSentenceItemWord = 8 // prompt asks for ~6; allow a little slack
	minExampleWords     = 4
	maxExampleWords     = 14
)

// tooLongForCard reports items the extractor should have mined rather than
// emitted whole (long sentences / prose).
func tooLongForCard(swedish, kind string) bool {
	if utf8.RuneCountInString(swedish) > maxItemRunes {
		return true
	}
	return kind == "sentence" && wordCount(swedish) > maxSentenceItemWord
}

// sanitize clears fields that are invalid but not worth a repair round
// (a bad cloze word falls back to the card generator's heuristic; a no-op
// typo correction is just noise).
func sanitize(in enrichInput, out *enrichedItem) {
	if out.ClozeWord != nil {
		if in.Kind != "sentence" || isStopword(*out.ClozeWord) || !containsWord(in.Swedish, *out.ClozeWord) {
			out.ClozeWord = nil
		} else {
			w := cleanToken(strings.TrimSpace(*out.ClozeWord))
			out.ClozeWord = &w
		}
	}
	if out.TypoCorrection != nil {
		t := strings.TrimSpace(*out.TypoCorrection)
		if t == "" || strings.EqualFold(t, strings.TrimSpace(in.Swedish)) {
			out.TypoCorrection = nil
		}
	}
	if out.GrammarNote != nil && strings.TrimSpace(*out.GrammarNote) == "" {
		out.GrammarNote = nil
	}
	if in.Kind == "sentence" {
		out.Example = nil
	}
}

// problems lists what's wrong with the enricher's answer for one item. An
// empty list means the item is good to save.
func problems(in enrichInput, out enrichedItem) []string {
	var ps []string
	if needsTranslation(in.Swedish, out.English) {
		ps = append(ps, `"english" is missing, a copy of the Swedish, or contains Swedish — give a real English translation`)
	}
	if in.Kind == "sentence" {
		return ps
	}
	ps = append(ps, ExampleProblems(in.Swedish, out.Example)...)
	return ps
}

// ExampleProblems validates an example sentence for headword swedish; an
// empty list means it's valid. Shared by the enricher, the card improver's
// check_example tool, and the improver's accept handler.
func ExampleProblems(swedish string, ex *Example) []string {
	if ex == nil {
		return []string{`"example" is missing — every word/phrase/verb needs one example sentence`}
	}
	var ps []string
	n := wordCount(ex.Swedish)
	if n < minExampleWords || n > maxExampleWords {
		ps = append(ps, `"example.swedish" must be a full sentence of 5-12 words`)
	}
	if strings.EqualFold(strings.TrimSpace(ex.Swedish), strings.TrimSpace(swedish)) {
		ps = append(ps, `"example.swedish" must be a sentence using the item, not the item itself`)
	}
	if !containsWord(ex.Swedish, ex.TargetWord) {
		ps = append(ps, `"example.target_word" must appear in "example.swedish" exactly as written (same inflection)`)
	} else if isStopword(ex.TargetWord) {
		ps = append(ps, `"example.target_word" must be the vocabulary word, not a stop word`)
	}
	if needsTranslation(ex.Swedish, ex.English) {
		ps = append(ps, `"example.english" must be an English translation of the example sentence`)
	}
	return ps
}
