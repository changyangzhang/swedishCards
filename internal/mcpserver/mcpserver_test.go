package mcpserver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"swedishCards/internal/store"
)

func connect(t *testing.T) (*mcp.ClientSession, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := New(st).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs, st
}

// call runs a tool; it returns the tool-error text, or "" after decoding the
// structured output into out.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		return res.Content[0].(*mcp.TextContent).Text
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
	return ""
}

func TestToolsAreAnnotated(t *testing.T) {
	cs, _ := connect(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = tool.Annotations.ReadOnlyHint
		if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Errorf("%s is not marked non-destructive", tool.Name)
		}
	}
	want := map[string]bool{"search_cards": true, "list_cards": true, "get_card": true, "create_card": false}
	if len(got) != len(want) {
		t.Errorf("tools = %v", got)
	}
	for name, ro := range want {
		if v, ok := got[name]; !ok || v != ro {
			t.Errorf("%s: present=%v readOnly=%v, want readOnly=%v", name, ok, v, ro)
		}
	}
}

func TestCreateThenRead(t *testing.T) {
	cs, _ := connect(t)
	args := map[string]any{
		"swedish": "leta efter", "english": "to look for", "kind": "verb", "grammar_note": "letar, letade, letat",
		"example": map[string]any{"swedish": "Jag letar efter mina nycklar.", "english": "I am looking for my keys.", "target_word": "letar efter"},
	}
	var created createOut
	if e := call(t, cs, "create_card", args, &created); e != "" {
		t.Fatal(e)
	}
	if !created.Created || created.Card.Swedish != "Att leta efter" {
		t.Errorf("created = %+v", created)
	}
	if created.Card.GrammarNote != "letar, letade, letat" || len(created.Card.Examples) != 1 {
		t.Errorf("details missing: %+v", created.Card)
	}

	args["english"] = "to seek"
	var again createOut
	if e := call(t, cs, "create_card", args, &again); e != "" {
		t.Fatal(e)
	}
	if again.Created || again.Card.ID != created.Card.ID || again.Card.English != "to look for" {
		t.Errorf("duplicate = %+v", again)
	}

	var found searchOut
	if e := call(t, cs, "search_cards", map[string]any{"query": "look for"}, &found); e != "" {
		t.Fatal(e)
	}
	if len(found.Cards) != 1 || found.Cards[0].ID != created.Card.ID {
		t.Errorf("search = %+v", found)
	}
	var list listOut
	if e := call(t, cs, "list_cards", map[string]any{}, &list); e != "" {
		t.Fatal(e)
	}
	if list.Total != 1 || len(list.Cards) != 1 {
		t.Errorf("list = %+v", list)
	}
	var one cardDetail
	if e := call(t, cs, "get_card", map[string]any{"id": created.Card.ID}, &one); e != "" {
		t.Fatal(e)
	}
	if one.Swedish != "Att leta efter" || one.Kind != "verb" {
		t.Errorf("get = %+v", one)
	}
}

func TestCreateSentenceUsesClozeWord(t *testing.T) {
	cs, st := connect(t)
	var out createOut
	if e := call(t, cs, "create_card", map[string]any{
		"swedish": "Vi ses imorgon kväll.", "english": "See you tomorrow evening.", "kind": "sentence", "cloze_word": "kväll",
	}, &out); e != "" {
		t.Fatal(e)
	}
	c, err := st.GetReviewCard(context.Background(), out.Card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.ClozeAnswer == nil || *c.ClozeAnswer != "kväll" || out.Card.ClozeWord != "kväll" {
		t.Errorf("cloze = %v / %q", c.ClozeAnswer, out.Card.ClozeWord)
	}
}

func TestToolErrors(t *testing.T) {
	cs, st := connect(t)
	base := func(kv ...any) map[string]any {
		m := map[string]any{"swedish": "hus", "english": "house", "kind": "word"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"blank swedish", "create_card", base("swedish", " "), "swedish"},
		{"bare att", "create_card", base("swedish", "att", "kind", "verb"), "swedish"},
		{"untranslated", "create_card", base("english", "hus"), "english"},
		{"bad kind", "create_card", base("kind", "example_sentence"), "kind"},
		{"too long", "create_card", base("swedish", strings.Repeat("å", maxTextRunes+1)), "too long"},
		{"bad example", "create_card", base("example", map[string]any{"swedish": "Ett hus.", "english": "A house.", "target_word": "bil"}), "target_word"},
		{"cloze on a word", "create_card", base("cloze_word", "hus"), "cloze_word"},
		{"cloze not in sentence", "create_card", base("swedish", "Vi ses imorgon.", "english", "See you tomorrow.", "kind", "sentence", "cloze_word", "bil"), "cloze_word"},
		{"example on a sentence", "create_card", base("swedish", "Vi ses imorgon.", "english", "See you tomorrow.", "kind", "sentence", "example", map[string]any{"swedish": "a", "english": "b", "target_word": "a"}), "example"},
		{"unknown card", "get_card", map[string]any{"id": 99}, "no card"},
		{"bad sort", "list_cards", map[string]any{"sort": "nope"}, "sort"},
		{"blank query", "search_cards", map[string]any{"query": " "}, "query"},
	} {
		if got := call(t, cs, tc.tool, tc.args, &struct{}{}); !strings.Contains(got, tc.want) {
			t.Errorf("%s: error %q, want it to mention %q", tc.name, got, tc.want)
		}
	}
	if n, _ := st.CountCards(context.Background()); n != 0 {
		t.Errorf("rejected input created %d cards", n)
	}
}
