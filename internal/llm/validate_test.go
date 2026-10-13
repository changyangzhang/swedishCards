package llm

import (
	"strings"
	"testing"
)

func TestNeedsTranslation(t *testing.T) {
	cases := []struct {
		swedish, english string
		want             bool
	}{
		// Good English translations — no repair needed.
		{"lediga jobb", "job vacancies", false},
		{"på nätet", "online, on the internet", false},
		{"Att kontakta", "to contact", false},
		{"hörnet", "the corner", false},

		// Missing.
		{"lediga jobb", "", true},
		{"lediga jobb", "   ", true},

		// Echoed Swedish (identical).
		{"lediga jobb", "lediga jobb", true},

		// Swedish left in the english field.
		{"Han kontaktar mig", "Han kontaktar mig direkt", true}, // marker "han"
		{"jobb", "söker jobb", true},                            // å/ä/ö via ö? no — "söker" has ö
		{"nätet", "på internet", true},                          // marker "på" + å/ä/ö
	}
	for _, c := range cases {
		if got := needsTranslation(c.swedish, c.english); got != c.want {
			t.Errorf("needsTranslation(%q,%q) = %v, want %v", c.swedish, c.english, got, c.want)
		}
	}
}

func TestContainsWord(t *testing.T) {
	cases := []struct {
		sentence, word string
		want           bool
	}{
		{"Jag letar efter jobb.", "letar", true},
		{"Jag letar efter jobb.", "jobb", true},  // trailing punctuation
		{"Jag letar efter jobb.", "Jobb", true},  // case-insensitive
		{"Jag letar efter jobb.", "leta", false}, // different inflection
		{"Jag letar efter jobb.", "", false},
		{"\"Utmattad\", sa hon.", "utmattad", true},
		{"Vi måste ta itu med problemet idag.", "ta itu med", true}, // phrase
		{"Vi måste ta tag i med problemet.", "ta itu med", false},
		{"Vi tar itu med det.", "ta itu med", false},
	}
	for _, c := range cases {
		if got := containsWord(c.sentence, c.word); got != c.want {
			t.Errorf("containsWord(%q,%q) = %v, want %v", c.sentence, c.word, got, c.want)
		}
	}
}

func TestExampleProblems(t *testing.T) {
	good := &Example{Swedish: "Jag brukar leta efter jobb på nätet.", English: "I usually look for jobs online.", TargetWord: "leta"}
	if ps := ExampleProblems("Att leta efter", good); len(ps) != 0 {
		t.Errorf("good example flagged: %v", ps)
	}
	if ps := ExampleProblems("x", nil); len(ps) != 1 {
		t.Errorf("nil example: %v", ps)
	}
	bad := &Example{Swedish: "leta efter", English: "leta efter", TargetWord: "letar"}
	// too short + equals headword + target missing + Swedish english
	if ps := ExampleProblems("leta efter", bad); len(ps) != 4 {
		t.Errorf("bad example problems = %v", ps)
	}
	stop := &Example{Swedish: "Jag brukar leta efter jobb på nätet.", English: "I usually look for jobs online.", TargetWord: "på"}
	if ps := ExampleProblems("leta efter", stop); len(ps) != 1 {
		t.Errorf("stopword target: %v", ps)
	}
}

func TestTooLongForCard(t *testing.T) {
	if tooLongForCard("Hur är läget?", "sentence") {
		t.Error("short sentence flagged")
	}
	if !tooLongForCard("Söker du mest via stora sajter på nätet eller direkt?", "sentence") {
		t.Error("9-word sentence not flagged")
	}
	if !tooLongForCard(strings.Repeat("a", 61), "phrase") {
		t.Error("61-char phrase not flagged")
	}
}
