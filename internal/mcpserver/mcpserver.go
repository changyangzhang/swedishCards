// Package mcpserver exposes the deck to AI agents over MCP: search, list, read
// and create cards. There are deliberately no edit, delete or review tools.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"swedishCards/internal/cards"
	"swedishCards/internal/llm"
	"swedishCards/internal/model"
	"swedishCards/internal/parser"
	"swedishCards/internal/store"
)

const (
	maxTextRunes = 200
	maxNoteRunes = 1000
	maxBodyBytes = 256 << 10
)

const instructions = `A personal Swedish flashcard deck. Search before creating a card. ` +
	`When creating a word, phrase or verb, also supply a short grammar note and an example sentence.`

// Handler serves the MCP endpoint. It performs no authentication; the caller
// must wrap it. Stateless, so clients survive the server stopping when idle.
func Handler(st *store.Store) http.Handler {
	srv := New(st)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxBodyBytes})
}

// New builds the MCP server and its tools.
func New(st *store.Store) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "swedish-cards", Version: "1.0.0"},
		&mcp.ServerOptions{Instructions: instructions})
	t := tools{st}
	no := false
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &no, OpenWorldHint: &no}

	mcp.AddTool(srv, &mcp.Tool{
		Name: "search_cards", Annotations: readOnly,
		Description: "Find cards whose Swedish or English contains the query (case-insensitive).",
	}, t.search)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_cards", Annotations: readOnly,
		Description: "List the deck page by page, newest first by default.",
	}, t.list)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_card", Annotations: readOnly,
		Description: "Get one card with its grammar note, cloze word and example sentences.",
	}, t.get)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "create_card",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &no, IdempotentHint: true, OpenWorldHint: &no},
		Description: "Add one card to the deck. If the Swedish is already in the deck nothing changes and the existing card is returned with created=false.",
	}, t.create)
	return srv
}

type tools struct{ st *store.Store }

// --- wire types ---

type cardSummary struct {
	ID          int64  `json:"id"`
	Swedish     string `json:"swedish"`
	English     string `json:"english"`
	Kind        string `json:"kind"`
	DueAt       string `json:"due_at" jsonschema:"when the card is next due, RFC 3339 UTC"`
	Repetitions int    `json:"repetitions" jsonschema:"successful reviews in a row"`
}

type example struct {
	Swedish    string `json:"swedish" jsonschema:"full Swedish sentence of 5-12 words"`
	English    string `json:"english" jsonschema:"English translation of the sentence"`
	TargetWord string `json:"target_word" jsonschema:"the vocabulary word exactly as inflected in the sentence"`
}

type cardDetail struct {
	cardSummary
	GrammarNote string    `json:"grammar_note,omitempty"`
	ClozeWord   string    `json:"cloze_word,omitempty"`
	Examples    []example `json:"examples,omitempty"`
}

type searchIn struct {
	Query string `json:"query" jsonschema:"Swedish or English text to look for"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum results, default 20, at most 50"`
}

type searchOut struct {
	Cards []cardSummary `json:"cards"`
}

type listIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"page size, default 50, at most 100"`
	Offset int    `json:"offset,omitempty" jsonschema:"number of cards to skip"`
	Sort   string `json:"sort,omitempty" jsonschema:"front, back, kind, reps, due or id (default)"`
	Dir    string `json:"dir,omitempty" jsonschema:"asc or desc (default)"`
}

type listOut struct {
	Cards []cardSummary `json:"cards"`
	Total int           `json:"total" jsonschema:"number of cards in the whole deck"`
}

type getIn struct {
	ID int64 `json:"id" jsonschema:"card id"`
}

type createIn struct {
	Swedish     string   `json:"swedish" jsonschema:"the Swedish word, phrase, verb or short sentence"`
	English     string   `json:"english" jsonschema:"English translation"`
	Kind        string   `json:"kind" jsonschema:"word, phrase, verb or sentence"`
	GrammarNote string   `json:"grammar_note,omitempty" jsonschema:"short note in English, e.g. gender and plural or verb forms"`
	ClozeWord   string   `json:"cloze_word,omitempty" jsonschema:"sentences only: the single word to blank out"`
	Example     *example `json:"example,omitempty" jsonschema:"words, phrases and verbs only: one example sentence"`
}

type createOut struct {
	Created bool       `json:"created" jsonschema:"false when the card already existed"`
	Card    cardDetail `json:"card"`
}

// --- handlers ---

func (t tools) search(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, searchOut{}, errors.New("query must not be empty")
	}
	rows, err := t.st.SearchCards(ctx, in.Query, clampLimit(in.Limit, 20, 50))
	if err != nil {
		return nil, searchOut{}, internal("search cards", err)
	}
	return nil, searchOut{Cards: summaries(rows)}, nil
}

func (t tools) list(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, listOut, error) {
	if in.Sort == "" {
		in.Sort = "id"
	}
	if _, ok := store.CardSortKey(in.Sort); !ok {
		return nil, listOut{}, errors.New("sort must be front, back, kind, reps, due or id")
	}
	if in.Dir != "" && in.Dir != "asc" && in.Dir != "desc" {
		return nil, listOut{}, errors.New("dir must be asc or desc")
	}
	rows, err := t.st.ListCards(ctx, clampLimit(in.Limit, 50, 100), max(in.Offset, 0), in.Sort, in.Dir)
	if err != nil {
		return nil, listOut{}, internal("list cards", err)
	}
	total, err := t.st.CountCards(ctx)
	if err != nil {
		return nil, listOut{}, internal("count cards", err)
	}
	return nil, listOut{Cards: summaries(rows), Total: total}, nil
}

func (t tools) get(ctx context.Context, _ *mcp.CallToolRequest, in getIn) (*mcp.CallToolResult, cardDetail, error) {
	d, err := t.detail(ctx, in.ID)
	return nil, d, err
}

func (t tools) create(ctx context.Context, _ *mcp.CallToolRequest, in createIn) (*mcp.CallToolResult, createOut, error) {
	nc, err := in.card()
	if err != nil {
		return nil, createOut{}, err
	}
	res, err := t.st.CreateCard(ctx, nc)
	if err != nil {
		return nil, createOut{}, internal("create card", err)
	}
	d, err := t.detail(ctx, res.CardID)
	if err != nil {
		return nil, createOut{}, err
	}
	return nil, createOut{Created: res.Inserted, Card: d}, nil
}

// card validates the input and turns it into a storable card. All problems are
// reported together so the agent can fix them in one retry.
func (in createIn) card() (store.NewCard, error) {
	swedish, english := oneLine(in.Swedish), oneLine(in.English)
	note, cloze := strings.TrimSpace(in.GrammarNote), oneLine(in.ClozeWord)
	kind := model.Kind(in.Kind)

	var ps []string
	switch kind {
	case model.KindWord, model.KindPhrase, model.KindSentence:
	case model.KindVerb:
		if low := strings.ToLower(swedish); low == "att" {
			swedish = ""
		} else if swedish != "" && !strings.HasPrefix(low, "att ") {
			swedish = "Att " + swedish
		}
	default:
		ps = append(ps, `"kind" must be word, phrase, verb or sentence`)
	}
	canonical := parser.Canonical(swedish, kind)
	if canonical == "" {
		ps = append(ps, `"swedish" must not be empty`)
	}
	if !llm.ValidEnglish(swedish, english) {
		ps = append(ps, `"english" must be an English translation, not empty or Swedish`)
	}
	for _, f := range []struct {
		name, val string
		max       int
	}{{"swedish", swedish, maxTextRunes}, {"english", english, maxTextRunes}, {"grammar_note", note, maxNoteRunes}} {
		if utf8.RuneCountInString(f.val) > f.max {
			ps = append(ps, fmt.Sprintf("%q is too long (at most %d characters)", f.name, f.max))
		}
	}

	var ex *store.ExampleSentence
	if in.Example != nil {
		e := llm.Example{Swedish: oneLine(in.Example.Swedish), English: oneLine(in.Example.English), TargetWord: oneLine(in.Example.TargetWord)}
		if kind == model.KindSentence {
			ps = append(ps, `"example" is not used for sentences; leave it out`)
		} else {
			ps = append(ps, llm.ExampleProblems(swedish, &e)...)
			if utf8.RuneCountInString(e.Swedish) > maxTextRunes || utf8.RuneCountInString(e.English) > maxTextRunes {
				ps = append(ps, fmt.Sprintf(`"example" is too long (at most %d characters per language)`, maxTextRunes))
			}
		}
		ex = &store.ExampleSentence{Swedish: e.Swedish, English: e.English, TargetWord: e.TargetWord}
	}
	if cloze != "" && kind != model.KindSentence {
		ps = append(ps, `"cloze_word" is only used for sentences; leave it out`)
	}
	if len(ps) > 0 {
		return store.NewCard{}, errors.New(strings.Join(ps, "; "))
	}

	gen := cards.Generate(kind, swedish, english, &cloze)
	if len(gen) == 0 {
		return store.NewCard{}, errors.New("no card can be made from this input")
	}
	g := gen[0]
	// Generate silently falls back to another word when the hint doesn't match.
	if cloze != "" && (g.ClozeAnswer == nil || !strings.EqualFold(*g.ClozeAnswer, strings.TrimRight(cloze, `.,!?;:"`))) {
		return store.NewCard{}, errors.New(`"cloze_word" must be a single word that appears in "swedish"`)
	}
	nc := store.NewCard{
		NoteText:    "MCP: " + swedish + " = " + english,
		Entry:       model.ParsedEntry{Kind: kind, Swedish: canonical, SwedishRaw: swedish, English: english},
		CardType:    g.CardType,
		Front:       g.Front,
		Back:        g.Back,
		ClozeAnswer: g.ClozeAnswer,
		Example:     ex,
	}
	if note != "" {
		nc.GrammarNote = &note
	}
	return nc, nil
}

func (t tools) detail(ctx context.Context, id int64) (cardDetail, error) {
	c, err := t.st.GetReviewCard(ctx, id)
	if err != nil {
		return cardDetail{}, internal("get card", err)
	}
	if c == nil {
		return cardDetail{}, fmt.Errorf("no card with id %d", id)
	}
	e, err := t.st.GetEntryByCardID(ctx, id)
	if err != nil {
		return cardDetail{}, internal("get entry", err)
	}
	if e == nil {
		return cardDetail{}, fmt.Errorf("no card with id %d", id)
	}
	exs, err := t.st.ListExampleSentencesForEntry(ctx, e.ID)
	if err != nil {
		return cardDetail{}, internal("list examples", err)
	}
	d := cardDetail{cardSummary: summary(c.ID, c.Front, c.Back, e.Kind, c.DueAt, c.Repetitions)}
	if e.GrammarNote != nil {
		d.GrammarNote = *e.GrammarNote
	}
	if c.ClozeAnswer != nil {
		d.ClozeWord = *c.ClozeAnswer
	}
	for _, ex := range exs {
		d.Examples = append(d.Examples, example(ex))
	}
	return d, nil
}

// --- helpers ---

func summaries(rows []store.CardListRow) []cardSummary {
	out := make([]cardSummary, len(rows))
	for i, r := range rows {
		out[i] = summary(r.ID, r.Front, r.Back, r.Kind, r.DueAt, r.Reps)
	}
	return out
}

func summary(id int64, front, back string, kind model.Kind, due time.Time, reps int) cardSummary {
	return cardSummary{ID: id, Swedish: front, English: back, Kind: llm.PromptKind(kind), DueAt: due.UTC().Format(time.RFC3339), Repetitions: reps}
}

// internal logs the real error and returns one that is safe to show the agent.
func internal(op string, err error) error {
	slog.Error("mcp: "+op, "err", err)
	return errors.New("internal error, try again later")
}

func clampLimit(n, def, most int) int {
	if n <= 0 {
		return def
	}
	return min(n, most)
}

// oneLine trims s and collapses all whitespace, including newlines.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
