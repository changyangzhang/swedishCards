package store

import (
	"context"
	"path/filepath"
	"testing"

	"swedishCards/internal/model"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newCard(kind model.Kind, canonical, raw, english string) NewCard {
	return NewCard{
		NoteText: "MCP: " + raw + " = " + english,
		Entry:    model.ParsedEntry{Kind: kind, Swedish: canonical, SwedishRaw: raw, English: english},
		CardType: model.CardTypeFlashSvEn,
		Front:    raw,
		Back:     english,
	}
}

func mustCreate(t *testing.T, st *Store, nc NewCard) int64 {
	t.Helper()
	res, err := st.CreateCard(context.Background(), nc)
	if err != nil {
		t.Fatalf("create %q: %v", nc.Front, err)
	}
	if !res.Inserted {
		t.Fatalf("create %q: want inserted", nc.Front)
	}
	return res.CardID
}

func rowCount(t *testing.T, st *Store, table string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreateCardStoresEverything(t *testing.T) {
	ctx := context.Background()
	st := openTemp(t)
	note := "en-word"
	nc := newCard(model.KindWord, "älg", "Älg", "moose")
	nc.GrammarNote = &note
	nc.Example = &ExampleSentence{Swedish: "Vi såg en älg igår.", English: "We saw a moose yesterday.", TargetWord: "älg"}
	id := mustCreate(t, st, nc)

	e, err := st.GetEntryByCardID(ctx, id)
	if err != nil || e == nil {
		t.Fatalf("entry: %v %v", e, err)
	}
	if e.English != "moose" || e.GrammarNote == nil || *e.GrammarNote != note {
		t.Errorf("entry = %+v", e)
	}
	exs, err := st.ListExampleSentencesForEntry(ctx, e.ID)
	if err != nil || len(exs) != 1 || exs[0] != *nc.Example {
		t.Errorf("examples = %+v, err %v", exs, err)
	}
	// A pending note would be re-enriched by OpenAI, overwriting this content.
	pending, err := st.ListNotesPendingEnrichment(ctx)
	if err != nil || len(pending) != 0 {
		t.Errorf("pending notes = %+v, err %v", pending, err)
	}
}

func TestCreateCardDuplicateLeavesDeckUntouched(t *testing.T) {
	ctx := context.Background()
	st := openTemp(t)
	id := mustCreate(t, st, newCard(model.KindWord, "hus", "hus", "house"))

	for name, nc := range map[string]NewCard{
		"same swedish":           newCard(model.KindWord, "hus", "Hus", "building"),
		"same swedish, new kind": newCard(model.KindPhrase, "hus", "hus", "a house"),
		"same card text":         newCard(model.KindWord, "other", "hus", "house"),
	} {
		res, err := st.CreateCard(ctx, nc)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Inserted || res.CardID != id {
			t.Errorf("%s: got %+v, want existing card %d", name, res, id)
		}
	}
	for _, table := range []string{"notes", "entries", "cards"} {
		if n := rowCount(t, st, table); n != 1 {
			t.Errorf("%s: %d rows, want 1", table, n)
		}
	}
	if c, _ := st.GetReviewCard(ctx, id); c.Back != "house" {
		t.Errorf("back changed to %q", c.Back)
	}
}

func TestCreateCardRollsBackOnFailure(t *testing.T) {
	st := openTemp(t)
	if _, err := st.db.Exec(`CREATE TRIGGER fail BEFORE INSERT ON cards BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateCard(context.Background(), newCard(model.KindWord, "hus", "hus", "house")); err == nil {
		t.Fatal("want error")
	}
	for _, table := range []string{"notes", "entries", "cards"} {
		if n := rowCount(t, st, table); n != 0 {
			t.Errorf("%s: %d rows left behind", table, n)
		}
	}
}

func TestCreateCardAgainAfterDelete(t *testing.T) {
	st := openTemp(t)
	nc := newCard(model.KindWord, "hus", "hus", "house")
	id := mustCreate(t, st, nc)
	if _, err := st.DeleteEntryByCardID(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, st, nc)
}

func TestSearchCards(t *testing.T) {
	st := openTemp(t)
	mustCreate(t, st, newCard(model.KindWord, "älg", "Älg", "moose"))
	mustCreate(t, st, newCard(model.KindVerb, "leta efter", "Att leta efter", "to search"))
	mustCreate(t, st, newCard(model.KindPhrase, "100% säker", "100% säker", "completely sure"))

	for q, want := range map[string]string{
		"ÄLG": "Älg", "moose": "Älg", "SEARCH": "Att leta efter", "att leta": "Att leta efter", "%": "100% säker",
	} {
		rows, err := st.SearchCards(context.Background(), q, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Front != want {
			t.Errorf("search %q = %+v, want only %q", q, rows, want)
		}
	}
	for _, q := range []string{"_", "  ", "saknas"} {
		if rows, err := st.SearchCards(context.Background(), q, 10); err != nil || len(rows) != 0 {
			t.Errorf("search %q = %+v, err %v; want none", q, rows, err)
		}
	}
	if rows, _ := st.SearchCards(context.Background(), "s", 1); len(rows) != 1 {
		t.Errorf("limit ignored: %d rows", len(rows))
	}
}
