package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"swedishCards/internal/model"
	"swedishCards/internal/parser"
)

//go:embed schema.sql
var schemaSQL string

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) DB() *sql.DB { return s.db }

func hashStr(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			h.Write([]byte{'|'})
		}
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func normalizedNoteHash(raw string) string {
	return hashStr(strings.ToLower(strings.TrimSpace(raw)))
}

func entryHash(kind model.Kind, swedish, english string) string {
	return hashStr(string(kind), swedish, english)
}

func exampleEntryHash(kind model.Kind, swedish string, sourceEntryID int64) string {
	return hashStr(string(kind), swedish, fmt.Sprintf("%d", sourceEntryID))
}

func cardHash(cardType model.CardType, front, back string) string {
	return hashStr(string(cardType), front, back)
}

// dbtx is satisfied by *sql.DB and *sql.Tx, so the insert helpers can run
// standalone or as part of a transaction.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type InsertNoteResult struct {
	NoteID   int64
	Inserted bool
}

func (s *Store) InsertNote(ctx context.Context, rawText string, noteDate *time.Time) (InsertNoteResult, error) {
	return insertNote(ctx, s.db, rawText, noteDate)
}

func insertNote(ctx context.Context, q dbtx, rawText string, noteDate *time.Time) (InsertNoteResult, error) {
	h := normalizedNoteHash(rawText)
	var dateStr *string
	if noteDate != nil {
		v := noteDate.Format("2006-01-02")
		dateStr = &v
	}

	res, err := q.ExecContext(ctx,
		`INSERT INTO notes (raw_text, note_date, hash) VALUES (?, ?, ?) ON CONFLICT(hash) DO NOTHING`,
		rawText, dateStr, h)
	if err != nil {
		return InsertNoteResult{}, fmt.Errorf("insert note: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		id, _ := res.LastInsertId()
		return InsertNoteResult{NoteID: id, Inserted: true}, nil
	}
	var id int64
	if err := q.QueryRowContext(ctx, `SELECT id FROM notes WHERE hash = ?`, h).Scan(&id); err != nil {
		return InsertNoteResult{}, fmt.Errorf("lookup existing note: %w", err)
	}
	return InsertNoteResult{NoteID: id, Inserted: false}, nil
}

type InsertEntryResult struct {
	EntryID  int64
	Inserted bool
}

func (s *Store) InsertEntry(ctx context.Context, noteID int64, e model.ParsedEntry) (InsertEntryResult, error) {
	return insertEntry(ctx, s.db, noteID, e)
}

func insertEntry(ctx context.Context, q dbtx, noteID int64, e model.ParsedEntry) (InsertEntryResult, error) {
	h := entryHash(e.Kind, e.Swedish, e.English)
	var englishCol any
	if e.English == "" {
		englishCol = nil
	} else {
		englishCol = e.English
	}

	res, err := q.ExecContext(ctx,
		`INSERT INTO entries (note_id, kind, swedish, swedish_raw, english, hash)
		 VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(hash) DO NOTHING`,
		noteID, string(e.Kind), e.Swedish, e.SwedishRaw, englishCol, h)
	if err != nil {
		return InsertEntryResult{}, fmt.Errorf("insert entry: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		id, _ := res.LastInsertId()
		return InsertEntryResult{EntryID: id, Inserted: true}, nil
	}
	var id int64
	if err := q.QueryRowContext(ctx, `SELECT id FROM entries WHERE hash = ?`, h).Scan(&id); err != nil {
		return InsertEntryResult{}, fmt.Errorf("lookup existing entry: %w", err)
	}
	return InsertEntryResult{EntryID: id, Inserted: false}, nil
}

type InsertCardResult struct {
	CardID   int64
	Inserted bool
}

func (s *Store) InsertCard(ctx context.Context, entryID int64, cardType model.CardType, front, back string, clozeAnswer *string) (InsertCardResult, error) {
	return insertCard(ctx, s.db, entryID, cardType, front, back, clozeAnswer)
}

func insertCard(ctx context.Context, q dbtx, entryID int64, cardType model.CardType, front, back string, clozeAnswer *string) (InsertCardResult, error) {
	h := cardHash(cardType, front, back)
	res, err := q.ExecContext(ctx,
		`INSERT INTO cards (entry_id, card_type, front, back, cloze_answer, hash)
		 VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(hash) DO NOTHING`,
		entryID, string(cardType), front, back, clozeAnswer, h)
	if err != nil {
		return InsertCardResult{}, fmt.Errorf("insert card: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		id, _ := res.LastInsertId()
		return InsertCardResult{CardID: id, Inserted: true}, nil
	}
	var id int64
	if err := q.QueryRowContext(ctx, `SELECT id FROM cards WHERE hash = ?`, h).Scan(&id); err != nil {
		return InsertCardResult{}, fmt.Errorf("lookup existing card: %w", err)
	}
	return InsertCardResult{CardID: id, Inserted: false}, nil
}

// NewCard is a complete, already-validated card to add to the deck.
type NewCard struct {
	NoteText    string // source note recorded for the entry
	Entry       model.ParsedEntry
	CardType    model.CardType
	Front       string
	Back        string
	ClozeAnswer *string
	GrammarNote *string
	Example     *ExampleSentence
}

// CreateCard adds a card with its note, entry and example sentence in one
// transaction. When the deck already has a card for the same Swedish (or with
// the same text) nothing is written and that card is returned with
// Inserted=false.
func (s *Store) CreateCard(ctx context.Context, nc NewCard) (InsertCardResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InsertCardResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Writing first takes SQLite's write lock, so a concurrent create can't
	// slip in between the duplicate check and the inserts.
	note, err := insertNote(ctx, tx, nc.NoteText, nil)
	if err != nil {
		return InsertCardResult{}, err
	}
	var existing int64
	err = tx.QueryRowContext(ctx, `
		SELECT c.id FROM cards c JOIN entries e ON e.id = c.entry_id
		WHERE e.swedish = ? AND e.kind != 'example_sentence'
		ORDER BY c.id LIMIT 1`, nc.Entry.Swedish).Scan(&existing)
	if err == nil {
		return InsertCardResult{CardID: existing}, nil
	}
	if err != sql.ErrNoRows {
		return InsertCardResult{}, fmt.Errorf("find duplicate: %w", err)
	}

	entry, err := insertEntry(ctx, tx, note.NoteID, nc.Entry)
	if err != nil {
		return InsertCardResult{}, err
	}
	card, err := insertCard(ctx, tx, entry.EntryID, nc.CardType, nc.Front, nc.Back, nc.ClozeAnswer)
	if err != nil || !card.Inserted {
		return card, err
	}
	now := time.Now().UTC()
	if err := updateEntryEnrichment(ctx, tx, EnrichEntryUpdate{
		EntryID:            entry.EntryID,
		SuggestedClozeWord: nc.ClozeAnswer,
		GrammarNote:        nc.GrammarNote,
		EnrichedAt:         now,
	}); err != nil {
		return InsertCardResult{}, err
	}
	if ex := nc.Example; ex != nil {
		if _, _, err := insertExampleSentence(ctx, tx, note.NoteID, entry.EntryID, ex.Swedish, ex.English, ex.TargetWord, now); err != nil {
			return InsertCardResult{}, err
		}
	}
	// Without this, /admin/enrich-pending would overwrite the supplied content.
	if err := markNoteEnriched(ctx, tx, note.NoteID, now); err != nil {
		return InsertCardResult{}, fmt.Errorf("mark note enriched: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return InsertCardResult{}, fmt.Errorf("commit: %w", err)
	}
	return card, nil
}

type CardListRow struct {
	ID         int64
	CardType   model.CardType
	Front      string
	Back       string
	Swedish    string
	Kind       model.Kind
	DueAt      time.Time
	LastReview *time.Time
	Reps       int
}

// cardSortColumns whitelists the sortable columns to their SQL expressions.
// Using a fixed map (never raw user input) keeps ORDER BY injection-safe.
var cardSortColumns = map[string]string{
	"front": "c.front",
	"back":  "c.back",
	"kind":  "e.kind",
	"reps":  "c.repetitions",
	"due":   "c.due_at",
	"id":    "c.id",
}

// CardSortKey reports whether key is a valid sortable column, returning its
// SQL expression. Lets the web layer validate ?sort= without duplicating the
// whitelist.
func CardSortKey(key string) (string, bool) {
	col, ok := cardSortColumns[key]
	return col, ok
}

// ListCards returns one page of cards. sortKey must be a key of
// cardSortColumns (falls back to "id"); dir is "asc" or "desc" (default desc).
// c.id is always appended as a tiebreaker for a stable order across pages.
func (s *Store) ListCards(ctx context.Context, limit, offset int, sortKey, dir string) ([]CardListRow, error) {
	col, ok := cardSortColumns[sortKey]
	if !ok {
		col = "c.id"
	}
	order := "DESC"
	if strings.EqualFold(dir, "asc") {
		order = "ASC"
	}
	return s.queryCardRows(ctx, fmt.Sprintf(`ORDER BY %s %s, c.id DESC LIMIT ? OFFSET ?`, col, order), limit, offset)
}

// SearchCards finds cards whose Swedish or English contains q,
// case-insensitively, shortest Swedish first. The entry's canonical Swedish is
// matched too because it is already lowercased (SQLite lower() is ASCII-only).
func (s *Store) SearchCards(ctx context.Context, q string, limit int) ([]CardListRow, error) {
	if strings.TrimSpace(q) == "" {
		return nil, nil
	}
	like := likePattern(q)
	return s.queryCardRows(ctx, `
		WHERE e.swedish LIKE ? ESCAPE '\'
		   OR lower(c.front) LIKE ? ESCAPE '\'
		   OR lower(c.back) LIKE ? ESCAPE '\'
		ORDER BY length(c.front) ASC, c.id ASC LIMIT ?`, like, like, like, limit)
}

// likePattern builds a lowercased "contains" LIKE pattern (use with
// ESCAPE '\').
func likePattern(q string) string {
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(strings.TrimSpace(q)))
	return "%" + esc + "%"
}

// queryCardRows runs the card list query with the given trailing clauses.
func (s *Store) queryCardRows(ctx context.Context, clauses string, args ...any) ([]CardListRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.card_type, c.front, c.back, e.swedish_raw, e.kind, c.due_at, c.last_reviewed, c.repetitions
		FROM cards c JOIN entries e ON e.id = c.entry_id `+clauses, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []CardListRow{}
	for rows.Next() {
		var r CardListRow
		var dueStr string
		var lastStr sql.NullString
		var kindStr, typeStr string
		if err := rows.Scan(&r.ID, &typeStr, &r.Front, &r.Back, &r.Swedish, &kindStr, &dueStr, &lastStr, &r.Reps); err != nil {
			return nil, err
		}
		r.CardType = model.CardType(typeStr)
		r.Kind = model.Kind(kindStr)
		if t, err := parseSQLiteTime(dueStr); err == nil {
			r.DueAt = t
		}
		if lastStr.Valid {
			if t, err := parseSQLiteTime(lastStr.String); err == nil {
				r.LastReview = &t
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CountCards(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cards`).Scan(&n)
	return n, err
}

func (s *Store) CountDueCards(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cards WHERE last_reviewed IS NOT NULL AND due_at <= datetime('now')`).Scan(&n)
	return n, err
}

func (s *Store) CountNewCards(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cards WHERE last_reviewed IS NULL`).Scan(&n)
	return n, err
}

// ReviewedTodayCount returns the number of DISTINCT cards reviewed today —
// the same count that gates the daily target, so relearn re-attempts don't
// inflate it. Used for the review-session progress bar.
func (s *Store) ReviewedTodayCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT card_id) FROM reviews WHERE reviewed_at >= date('now')`).Scan(&n)
	return n, err
}

type EntryRow struct {
	ID                 int64
	NoteID             int64
	Kind               model.Kind
	Swedish            string
	SwedishRaw         string
	English            string  // empty when NULL
	SuggestedClozeWord *string // nil when NULL
	GrammarNote        *string // nil when NULL
	TypoCorrection     *string // nil when NULL
}

const entryRowCols = `id, note_id, kind, swedish, swedish_raw, english, suggested_cloze_word, grammar_note, typo_correction`

func scanEntryRow(row interface{ Scan(...any) error }) (EntryRow, error) {
	var e EntryRow
	var kindStr string
	var english, cloze, grammar, typo sql.NullString
	if err := row.Scan(&e.ID, &e.NoteID, &kindStr, &e.Swedish, &e.SwedishRaw, &english, &cloze, &grammar, &typo); err != nil {
		return EntryRow{}, err
	}
	e.Kind = model.Kind(kindStr)
	if english.Valid {
		e.English = english.String
	}
	e.SuggestedClozeWord = strPtr(cloze)
	e.GrammarNote = strPtr(grammar)
	e.TypoCorrection = strPtr(typo)
	return e, nil
}

func strPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

// GetEntryByID returns one entry, or nil if it doesn't exist.
func (s *Store) GetEntryByID(ctx context.Context, id int64) (*EntryRow, error) {
	e, err := scanEntryRow(s.db.QueryRowContext(ctx, `SELECT `+entryRowCols+` FROM entries WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// SearchEntries finds card-bearing entries (not example sentences) whose
// Swedish (canonical, already lowercased — SQLite lower() is ASCII-only) or
// English contains q, case-insensitively. Used by the card
// improver agent to spot duplicates and related words.
func (s *Store) SearchEntries(ctx context.Context, q string, excludeID int64, limit int) ([]EntryRow, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	like := likePattern(q)
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+entryRowCols+` FROM entries
		WHERE kind != 'example_sentence' AND id != ?
		  AND (swedish LIKE ? ESCAPE '\' OR lower(COALESCE(english, '')) LIKE ? ESCAPE '\')
		ORDER BY length(swedish_raw) ASC
		LIMIT ?`, excludeID, like, like, limit)
	if err != nil {
		return nil, fmt.Errorf("search entries: %w", err)
	}
	defer rows.Close()
	var out []EntryRow
	for rows.Next() {
		e, err := scanEntryRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListAllEntries returns every entry currently stored. Used by the startup
// backfill to regenerate cards (idempotent via card hash).
func (s *Store) ListAllEntries(ctx context.Context) ([]EntryRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+entryRowCols+` FROM entries`)
	if err != nil {
		return nil, fmt.Errorf("list entries: %w", err)
	}
	defer rows.Close()

	var out []EntryRow
	for rows.Next() {
		e, err := scanEntryRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListEntriesByNote returns the entries for one note, in insertion order.
func (s *Store) ListEntriesByNote(ctx context.Context, noteID int64) ([]EntryRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+entryRowCols+` FROM entries WHERE note_id = ? AND source_entry_id IS NULL ORDER BY id ASC`,
		noteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EntryRow
	for rows.Next() {
		e, err := scanEntryRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EnrichEntryUpdate is the payload of an entry-level enrichment write.
type EnrichEntryUpdate struct {
	EntryID            int64
	English            string // empty => keep existing
	SuggestedClozeWord *string
	GrammarNote        *string
	TypoCorrection     *string
	EnrichedAt         time.Time
}

// UpdateEntryEnrichment writes Gemini-supplied fields onto an existing entry.
// English is overwritten only when non-empty (so we don't clobber user-provided
// translations with an empty string).
func (s *Store) UpdateEntryEnrichment(ctx context.Context, u EnrichEntryUpdate) error {
	return updateEntryEnrichment(ctx, s.db, u)
}

func updateEntryEnrichment(ctx context.Context, q dbtx, u EnrichEntryUpdate) error {
	var englishArg any
	if u.English != "" {
		englishArg = u.English
	}
	_, err := q.ExecContext(ctx, `
		UPDATE entries
		   SET english = COALESCE(?, english),
		       suggested_cloze_word = ?,
		       grammar_note = ?,
		       typo_correction = ?,
		       enriched_at = ?
		 WHERE id = ?`,
		englishArg,
		nullStr(u.SuggestedClozeWord),
		nullStr(u.GrammarNote),
		nullStr(u.TypoCorrection),
		u.EnrichedAt.UTC().Format("2006-01-02 15:04:05"),
		u.EntryID,
	)
	if err != nil {
		return fmt.Errorf("update entry enrichment: %w", err)
	}
	return nil
}

// UpdateEntryContent sets english and/or grammar_note on an entry, leaving
// any nil argument (and every other column) untouched. Used for user-applied
// edits, so enriched_at is not stamped.
func (s *Store) UpdateEntryContent(ctx context.Context, entryID int64, english, grammarNote *string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE entries
		   SET english = COALESCE(?, english),
		       grammar_note = COALESCE(?, grammar_note)
		 WHERE id = ?`,
		nullStr(english), nullStr(grammarNote), entryID)
	if err != nil {
		return fmt.Errorf("update entry content: %w", err)
	}
	return nil
}

// InsertExampleSentence creates an LLM-generated example sentence as a new
// `example_sentence` entry linked back to the source word entry. Idempotent.
func (s *Store) InsertExampleSentence(
	ctx context.Context,
	noteID, sourceEntryID int64,
	swedish, english, targetWord string,
	enrichedAt time.Time,
) (int64, bool, error) {
	return insertExampleSentence(ctx, s.db, noteID, sourceEntryID, swedish, english, targetWord, enrichedAt)
}

func insertExampleSentence(
	ctx context.Context,
	q dbtx,
	noteID, sourceEntryID int64,
	swedish, english, targetWord string,
	enrichedAt time.Time,
) (int64, bool, error) {
	swedishCanon := parser.Canonical(swedish, model.KindExampleSentence)
	h := exampleEntryHash(model.KindExampleSentence, swedishCanon, sourceEntryID)
	res, err := q.ExecContext(ctx, `
		INSERT INTO entries (note_id, source_entry_id, kind, swedish, swedish_raw, english, suggested_cloze_word, hash, enriched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(hash) DO NOTHING`,
		noteID, sourceEntryID, string(model.KindExampleSentence),
		swedishCanon, swedish, english, targetWord, h,
		enrichedAt.UTC().Format("2006-01-02 15:04:05"),
	)
	if err != nil {
		return 0, false, fmt.Errorf("insert example sentence: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		id, _ := res.LastInsertId()
		return id, true, nil
	}
	var id int64
	if err := q.QueryRowContext(ctx, `SELECT id FROM entries WHERE hash = ?`, h).Scan(&id); err != nil {
		return 0, false, err
	}
	return id, false, nil
}

// MarkNoteEnriched stamps a note as having been processed by Gemini.
func (s *Store) MarkNoteEnriched(ctx context.Context, noteID int64, at time.Time) error {
	return markNoteEnriched(ctx, s.db, noteID, at)
}

func markNoteEnriched(ctx context.Context, q dbtx, noteID int64, at time.Time) error {
	_, err := q.ExecContext(ctx,
		`UPDATE notes SET enriched_at = ? WHERE id = ?`,
		at.UTC().Format("2006-01-02 15:04:05"), noteID)
	return err
}

// NotePending is a note awaiting (or that failed) enrichment.
type NotePending struct {
	ID      int64
	RawText string
}

// ListNotesPendingEnrichment returns notes with enriched_at IS NULL.
func (s *Store) ListNotesPendingEnrichment(ctx context.Context) ([]NotePending, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, raw_text FROM notes WHERE enriched_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NotePending
	for rows.Next() {
		var n NotePending
		if err := rows.Scan(&n.ID, &n.RawText); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func nullStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// DayCount is one (date, count) pair for stats histograms.
type DayCount struct {
	Date  time.Time
	Count int
}

// ReviewsByDay returns one DayCount per distinct day in the last `days` days,
// ordered by date ASC. Days with zero reviews are NOT included; the caller
// should fill in gaps.
func (s *Store) ReviewsByDay(ctx context.Context, days int) ([]DayCount, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT date(reviewed_at) AS d, COUNT(*) AS n
		FROM reviews
		WHERE reviewed_at >= date('now', ?)
		GROUP BY d
		ORDER BY d ASC`,
		fmt.Sprintf("-%d days", days-1))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DayCount
	for rows.Next() {
		var dateStr string
		var n int
		if err := rows.Scan(&dateStr, &n); err != nil {
			return nil, err
		}
		t, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			continue
		}
		out = append(out, DayCount{Date: t, Count: n})
	}
	return out, rows.Err()
}

// DueByDay returns the number of cards due on each day for the next `days` days.
// Cards already overdue (due_at <= now) are bucketed into today.
func (s *Store) DueByDay(ctx context.Context, days int) ([]DayCount, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			date(MAX(due_at, datetime('now'))) AS d,
			COUNT(*) AS n
		FROM cards
		WHERE last_reviewed IS NOT NULL
		  AND due_at < date('now', ?)
		GROUP BY d
		ORDER BY d ASC`,
		fmt.Sprintf("+%d days", days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DayCount
	for rows.Next() {
		var dateStr string
		var n int
		if err := rows.Scan(&dateStr, &n); err != nil {
			return nil, err
		}
		t, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			continue
		}
		out = append(out, DayCount{Date: t, Count: n})
	}
	return out, rows.Err()
}

// ReviewAccuracy returns (Good+Easy)/total across all reviews.
// Returns (0, 0) when there are no reviews.
func (s *Store) ReviewAccuracy(ctx context.Context) (rate float64, total int, err error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN rating >= 4 THEN 1 ELSE 0 END), 0),
			COUNT(*)
		FROM reviews`)
	var good int
	if err := row.Scan(&good, &total); err != nil {
		return 0, 0, err
	}
	if total == 0 {
		return 0, 0, nil
	}
	return float64(good) / float64(total), total, nil
}

// TypoSuggestion is a pending Gemini typo correction for one entry.
type TypoSuggestion struct {
	EntryID    int64
	Kind       model.Kind
	SwedishRaw string
	Suggested  string
}

// ListPendingTypos returns entries that have a Gemini typo_correction set.
func (s *Store) ListPendingTypos(ctx context.Context) ([]TypoSuggestion, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, kind, swedish_raw, typo_correction
		 FROM entries WHERE typo_correction IS NOT NULL ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TypoSuggestion
	for rows.Next() {
		var t TypoSuggestion
		var kindStr string
		if err := rows.Scan(&t.EntryID, &kindStr, &t.SwedishRaw, &t.Suggested); err != nil {
			return nil, err
		}
		t.Kind = model.Kind(kindStr)
		out = append(out, t)
	}
	return out, rows.Err()
}

// AcceptTypoCorrection rewrites swedish_raw + swedish + hash on the entry to
// use the suggested form, clears typo_correction, and deletes existing cards
// for the entry so the caller can regenerate them. Returns the entry's new
// (kind, swedish_raw, english, suggested_cloze_word) so the caller can call
// cards.Generate.
func (s *Store) AcceptTypoCorrection(ctx context.Context, entryID int64) (kind model.Kind, swedishRaw, english string, clozeHint *string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		kindStr    string
		oldEnglish sql.NullString
		typo       sql.NullString
		cloze      sql.NullString
	)
	err = tx.QueryRowContext(ctx,
		`SELECT kind, english, typo_correction, suggested_cloze_word FROM entries WHERE id = ?`,
		entryID).Scan(&kindStr, &oldEnglish, &typo, &cloze)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("load entry: %w", err)
	}
	if !typo.Valid || typo.String == "" {
		return "", "", "", nil, fmt.Errorf("no typo correction pending for entry %d", entryID)
	}

	kind = model.Kind(kindStr)
	swedishRaw = typo.String
	if oldEnglish.Valid {
		english = oldEnglish.String
	}
	clozeHint = strPtr(cloze)

	canon := parser.Canonical(swedishRaw, kind)
	newHash := entryHash(kind, canon, english)

	if _, err = tx.ExecContext(ctx,
		`UPDATE entries
		   SET swedish = ?, swedish_raw = ?, hash = ?, typo_correction = NULL
		 WHERE id = ?`,
		canon, swedishRaw, newHash, entryID,
	); err != nil {
		return "", "", "", nil, fmt.Errorf("update entry: %w", err)
	}

	if _, err = tx.ExecContext(ctx,
		`DELETE FROM cards WHERE entry_id = ?`, entryID,
	); err != nil {
		return "", "", "", nil, fmt.Errorf("delete cards: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return "", "", "", nil, fmt.Errorf("commit: %w", err)
	}
	return kind, swedishRaw, english, clozeHint, nil
}

// DismissTypoCorrection clears the typo_correction without changing swedish_raw.
func (s *Store) DismissTypoCorrection(ctx context.Context, entryID int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE entries SET typo_correction = NULL WHERE id = ?`, entryID)
	return err
}

// GetDistractors returns up to n distinct strings drawn from the named column
// of OTHER cards. Used by the multiple-choice review UI to build wrong-option
// buttons. Allowed columns: "front", "back", "cloze_answer".
//
// The current card and the correct answer are excluded (case-insensitive).
func (s *Store) GetDistractors(ctx context.Context, column string, excludeID int64, correct string, n int) ([]string, error) {
	switch column {
	case "front", "back", "cloze_answer":
	default:
		return nil, fmt.Errorf("invalid column: %s", column)
	}
	query := fmt.Sprintf(`SELECT DISTINCT %s FROM cards
		WHERE id != ?
		  AND %s IS NOT NULL AND %s != ''
		  AND LOWER(%s) != LOWER(?)
		ORDER BY RANDOM() LIMIT ?`,
		column, column, column, column)
	rows, err := s.db.QueryContext(ctx, query, excludeID, correct, n)
	if err != nil {
		return nil, fmt.Errorf("get distractors: %w", err)
	}
	defer rows.Close()
	out := make([]string, 0, n)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeleteNote removes a note and (via FK cascade) all its entries, cards, and
// reviews. Used by the import handler to roll back when smart-parse fails so
// the user can retry the same paste.
func (s *Store) DeleteNote(ctx context.Context, noteID int64) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM notes WHERE id = ?`, noteID)
	if err != nil {
		return 0, fmt.Errorf("delete note: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// DeleteEntryByCardID deletes the entry that owns this card. Schema cascades
// then remove the card itself, its reviews, and any example_sentence entries
// linked via source_entry_id. Returns the number of entries actually deleted
// (0 if the card didn't exist).
func (s *Store) DeleteEntryByCardID(ctx context.Context, cardID int64) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM entries
		 WHERE id = (SELECT entry_id FROM cards WHERE id = ?)`,
		cardID)
	if err != nil {
		return 0, fmt.Errorf("delete entry: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// DeleteEntriesByCardIDs is the bulk counterpart of DeleteEntryByCardID.
// All deletes run in a single transaction; cascades handle cards, reviews,
// and example_sentence children. Returns the count of entries deleted.
func (s *Store) DeleteEntriesByCardIDs(ctx context.Context, cardIDs []int64) (int, error) {
	if len(cardIDs) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	total := 0
	stmt, err := tx.PrepareContext(ctx,
		`DELETE FROM entries
		 WHERE id = (SELECT entry_id FROM cards WHERE id = ?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare: %w", err)
	}
	defer stmt.Close()

	for _, id := range cardIDs {
		res, err := stmt.ExecContext(ctx, id)
		if err != nil {
			return total, fmt.Errorf("delete entry for card %d: %w", id, err)
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}

	if err := tx.Commit(); err != nil {
		return total, fmt.Errorf("commit: %w", err)
	}
	return total, nil
}

// ExampleSentence is one of (possibly many) Gemini-generated example sentences
// attached to a word/phrase/verb entry.
type ExampleSentence struct {
	Swedish    string
	English    string
	TargetWord string
}

// ListExampleSentencesForEntry returns example_sentence entries whose source is
// the given entry. Used at review time to present a word card as a cloze
// (using one of its example sentences) instead of a translation.
func (s *Store) ListExampleSentencesForEntry(ctx context.Context, sourceEntryID int64) ([]ExampleSentence, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT swedish_raw, english, suggested_cloze_word
		FROM entries
		WHERE kind = 'example_sentence' AND source_entry_id = ?`, sourceEntryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExampleSentence
	for rows.Next() {
		var es ExampleSentence
		var english, target sql.NullString
		if err := rows.Scan(&es.Swedish, &english, &target); err != nil {
			return nil, err
		}
		if english.Valid {
			es.English = english.String
		}
		if target.Valid {
			es.TargetWord = target.String
		}
		out = append(out, es)
	}
	return out, rows.Err()
}

// GetEntryByCardID returns the entry that owns this card, including the LLM-
// enriched fields the review layer needs to pick a presentation mode.
func (s *Store) GetEntryByCardID(ctx context.Context, cardID int64) (*EntryRow, error) {
	e, err := scanEntryRow(s.db.QueryRowContext(ctx, `
		SELECT `+entryRowCols+` FROM entries
		WHERE id = (SELECT entry_id FROM cards WHERE id = ?)`, cardID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// FixLegacyClozeFronts normalizes cards whose `front` still contains the
// `____` placeholder from the pre-refactor schema (when cloze cards stored
// the masked sentence as their front). After the 1-card-per-entry refactor,
// the front should be the FULL Swedish text — rotateBlank inserts the blank
// at render time. Returns the number of cards updated.
func (s *Store) FixLegacyClozeFronts(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.card_type, c.back, e.swedish_raw
		FROM cards c JOIN entries e ON e.id = c.entry_id
		WHERE instr(c.front, '____') > 0`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type row struct {
		id       int64
		cardType string
		back     string
		newFront string
	}
	var fixes []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.cardType, &r.back, &r.newFront); err != nil {
			return 0, err
		}
		fixes = append(fixes, r)
	}
	for _, f := range fixes {
		newHash := cardHash(model.CardType(f.cardType), f.newFront, f.back)
		if _, err := s.db.ExecContext(ctx,
			`UPDATE cards SET front = ?, hash = ? WHERE id = ?`,
			f.newFront, newHash, f.id); err != nil {
			return 0, fmt.Errorf("fix card %d: %w", f.id, err)
		}
	}
	return len(fixes), nil
}

// PruneCards enforces the new "one card per entry, no cards for example_sentence
// entries" invariant on existing data. Returns counts for logging.
func (s *Store) PruneCards(ctx context.Context) (deleted int, err error) {
	// Drop all cards attached to example_sentence entries.
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM cards
		WHERE entry_id IN (SELECT id FROM entries WHERE kind = 'example_sentence')`)
	if err != nil {
		return 0, fmt.Errorf("delete example_sentence cards: %w", err)
	}
	n, _ := res.RowsAffected()
	deleted += int(n)

	// For entries with multiple cards, keep the one with the most progress
	// (highest repetitions, then highest ease_factor, then lowest id) and
	// delete the rest. We do this entry-by-entry so we never delete by
	// accident the only card a user has been reviewing.
	rows, err := s.db.QueryContext(ctx, `
		SELECT entry_id FROM cards GROUP BY entry_id HAVING count(*) > 1`)
	if err != nil {
		return deleted, fmt.Errorf("find duplicate-card entries: %w", err)
	}
	defer rows.Close()
	var entryIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return deleted, err
		}
		entryIDs = append(entryIDs, id)
	}

	for _, eid := range entryIDs {
		// Pick the survivor.
		var survivorID int64
		err := s.db.QueryRowContext(ctx, `
			SELECT id FROM cards WHERE entry_id = ?
			ORDER BY repetitions DESC, ease_factor DESC, id ASC LIMIT 1`, eid).Scan(&survivorID)
		if err != nil {
			return deleted, fmt.Errorf("pick survivor for entry %d: %w", eid, err)
		}
		// Delete the rest.
		res, err := s.db.ExecContext(ctx,
			`DELETE FROM cards WHERE entry_id = ? AND id != ?`, eid, survivorID)
		if err != nil {
			return deleted, fmt.Errorf("delete duplicates for entry %d: %w", eid, err)
		}
		n, _ := res.RowsAffected()
		deleted += int(n)
	}

	return deleted, nil
}

// ListCardTypesForEntry returns the set of card_type values that already have
// at least one card for the given entry. Used by backfill to avoid re-emitting
// a card variant that already exists (which would clobber any manual edits).
func (s *Store) ListCardTypesForEntry(ctx context.Context, entryID int64) (map[model.CardType]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT card_type FROM cards WHERE entry_id = ?`, entryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.CardType]bool{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out[model.CardType(t)] = true
	}
	return out, rows.Err()
}

// GetIntSetting returns an integer setting by key. Returns (fallback, nil) when
// the key isn't present in the settings table.
func (s *Store) GetIntSetting(ctx context.Context, key string, fallback int) (int, error) {
	var v string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	if err != nil {
		return fallback, err
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback, nil
	}
	return n, nil
}

// SetIntSetting upserts an integer setting.
func (s *Store) SetIntSetting(ctx context.Context, key string, value int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, strconv.Itoa(value))
	if err != nil {
		return fmt.Errorf("set int setting: %w", err)
	}
	return nil
}

// SeedIntSettingIfAbsent sets the key to value only if no row exists yet.
// Used to seed defaults from env without overwriting user-set values.
func (s *Store) SeedIntSettingIfAbsent(ctx context.Context, key string, value int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO NOTHING`,
		key, strconv.Itoa(value))
	return err
}

// GetEntryKind returns the entry kind for the entry that owns the given card.
// Returns empty string if the card or its entry doesn't exist.
func (s *Store) GetEntryKind(ctx context.Context, cardID int64) (string, error) {
	var kind string
	err := s.db.QueryRowContext(ctx, `
		SELECT e.kind FROM entries e
		JOIN cards c ON c.entry_id = e.id
		WHERE c.id = ?`, cardID).Scan(&kind)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return kind, err
}

// UpdateCard rewrites front/back/cloze_answer of a card and recomputes its
// hash. Returns an error if the new hash collides with another existing card.
func (s *Store) UpdateCard(ctx context.Context, id int64, front, back string, clozeAnswer *string) error {
	var cardType string
	err := s.db.QueryRowContext(ctx,
		`SELECT card_type FROM cards WHERE id = ?`, id).Scan(&cardType)
	if err != nil {
		return fmt.Errorf("load card: %w", err)
	}
	h := cardHash(model.CardType(cardType), front, back)
	_, err = s.db.ExecContext(ctx,
		`UPDATE cards SET front = ?, back = ?, cloze_answer = ?, hash = ? WHERE id = ?`,
		front, back, clozeAnswer, h, id)
	if err != nil {
		return fmt.Errorf("update card: %w", err)
	}
	return nil
}

// QueueDiagnostic explains why NextCardForReview returned no card.
type QueueDiagnostic struct {
	NewWaiting    int        // cards never reviewed
	DueWaiting    int        // cards reviewed before, due now
	ReviewsToday  int        // total reviews today (new + due)
	NewIntroduced int        // of ReviewsToday, those where prev_interval=0
	NextDueAt     *time.Time // earliest future-due card, if any
	NextDueFront  string
}

// DiagnoseEmptyQueue returns context for the /review empty state.
func (s *Store) DiagnoseEmptyQueue(ctx context.Context) (*QueueDiagnostic, error) {
	d := &QueueDiagnostic{}

	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cards WHERE last_reviewed IS NULL`).Scan(&d.NewWaiting); err != nil {
		return nil, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cards WHERE last_reviewed IS NOT NULL AND due_at <= datetime('now')`).
		Scan(&d.DueWaiting); err != nil {
		return nil, err
	}
	// Distinct-card counts so relearn re-attempts don't inflate the numbers
	// shown in the empty-state UI.
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT card_id) FROM reviews WHERE reviewed_at >= date('now')`).
		Scan(&d.ReviewsToday); err != nil {
		return nil, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT card_id) FROM reviews
		 WHERE reviewed_at >= date('now') AND prev_interval = 0`).
		Scan(&d.NewIntroduced); err != nil {
		return nil, err
	}

	var dueStr sql.NullString
	var front sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT due_at, front FROM cards
		WHERE last_reviewed IS NOT NULL AND due_at > datetime('now')
		ORDER BY due_at ASC LIMIT 1`).Scan(&dueStr, &front)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if dueStr.Valid {
		if t, err := parseSQLiteTime(dueStr.String); err == nil {
			d.NextDueAt = &t
		}
		if front.Valid {
			d.NextDueFront = front.String
		}
	}
	return d, nil
}

// ReviewDatesDesc returns distinct review days in descending order, capped at
// `limit`. Used to compute streak.
func (s *Store) ReviewDatesDesc(ctx context.Context, limit int) ([]time.Time, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT date(reviewed_at) AS d FROM reviews ORDER BY d DESC LIMIT ?`,
		limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			continue
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ReviewCard is everything the review handler needs to render a card.
type ReviewCard struct {
	ID           int64
	CardType     model.CardType
	Front        string
	Back         string
	ClozeAnswer  *string
	EaseFactor   float64
	IntervalDays int
	Repetitions  int
	Lapses       int
	DueAt        time.Time
	LastReviewed *time.Time
	IsNew        bool
}

func scanReviewCard(row interface {
	Scan(...any) error
}) (*ReviewCard, error) {
	var c ReviewCard
	var cardType string
	var clozeAnswer sql.NullString
	var dueStr string
	var lastStr sql.NullString
	err := row.Scan(&c.ID, &cardType, &c.Front, &c.Back, &clozeAnswer,
		&c.EaseFactor, &c.IntervalDays, &c.Repetitions, &c.Lapses,
		&dueStr, &lastStr)
	if err != nil {
		return nil, err
	}
	c.CardType = model.CardType(cardType)
	if clozeAnswer.Valid {
		v := clozeAnswer.String
		c.ClozeAnswer = &v
	}
	if t, err := parseSQLiteTime(dueStr); err == nil {
		c.DueAt = t
	}
	if lastStr.Valid {
		if t, err := parseSQLiteTime(lastStr.String); err == nil {
			c.LastReviewed = &t
		}
	}
	c.IsNew = !lastStr.Valid
	return &c, nil
}

const reviewCardCols = `id, card_type, front, back, cloze_answer, ease_factor, interval_days, repetitions, lapses, due_at, last_reviewed`

// NextCardForReview returns the next card the user should see, or nil if no
// card is eligible right now.
//
// `dailyTarget` is the TOTAL daily-review budget — new cards + due-again cards
// combined — so the user gets a steady mix every day instead of "20 brand-new
// cards" or "200 reviews of old cards" depending on deck state. Once the
// budget is spent, the queue returns nil even if more cards are technically
// available; the user can override with /settings/extend or the
// "Review next card anyway" button.
//
// Within the budget, when both kinds are available, the routine prefers
// whichever side is currently under its target share. newTargetRatio (e.g.
// 0.30 = 30%) is the share of the budget aimed at NEW cards. Due cards take
// the rest — keeping SRS schedules timely takes priority on a tie.
func (s *Store) NextCardForReview(ctx context.Context, dailyTarget int, newTargetRatio float64) (*ReviewCard, error) {
	if dailyTarget <= 0 {
		return nil, nil
	}

	// totalToday counts DISTINCT cards reviewed today, so within-session
	// re-attempts (relearn queue) don't burn the daily budget. newToday counts
	// distinct cards whose first-today review was prev_interval=0.
	var totalToday, newToday int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT card_id) FROM reviews
		 WHERE reviewed_at >= date('now')`).Scan(&totalToday); err != nil {
		return nil, fmt.Errorf("count reviews today: %w", err)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT card_id) FROM reviews
		 WHERE reviewed_at >= date('now') AND prev_interval = 0`).Scan(&newToday); err != nil {
		return nil, fmt.Errorf("count new today: %w", err)
	}

	// Under daily target: prefer fresh (new/due). If none, fall through to
	// the relearn pool.
	if totalToday < dailyTarget {
		fresh, err := s.pickFreshCard(ctx, totalToday, newToday, newTargetRatio)
		if err != nil {
			return nil, err
		}
		if fresh != nil {
			return fresh, nil
		}
	}

	// Either we're at cap or there are no fresh cards left — serve the
	// relearn queue (cards whose last review today was Again).
	return s.peekRelearnCard(ctx)
}

// pickFreshCard returns the next new-or-due card given the current daily
// counters, or nil if nothing fresh is available.
func (s *Store) pickFreshCard(ctx context.Context, totalToday, newToday int, newTargetRatio float64) (*ReviewCard, error) {
	dueCard, err := s.peekDueCard(ctx)
	if err != nil {
		return nil, err
	}
	newCard, err := s.peekNewCard(ctx)
	if err != nil {
		return nil, err
	}
	if dueCard != nil && newCard == nil {
		return dueCard, nil
	}
	if newCard != nil && dueCard == nil {
		return newCard, nil
	}
	if dueCard == nil && newCard == nil {
		return nil, nil
	}
	// Both available — pick by ratio. If we haven't hit the new-card share
	// yet, serve a new one; otherwise serve due.
	var newShare float64
	if totalToday > 0 {
		newShare = float64(newToday) / float64(totalToday)
	}
	if newShare < newTargetRatio {
		return newCard, nil
	}
	return dueCard, nil
}

// peekRelearnCard returns a card whose most-recent review today was Again
// (rating=1) — i.e. still-wrong-today. These are re-served after the fresh
// budget is exhausted so mistakes get drilled until correct, without burning
// the daily cap.
func (s *Store) peekRelearnCard(ctx context.Context) (*ReviewCard, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+reviewCardCols+` FROM cards c
		 WHERE (
		   SELECT rating FROM reviews r
		   WHERE r.card_id = c.id AND r.reviewed_at >= date('now')
		   ORDER BY r.reviewed_at DESC, r.id DESC LIMIT 1
		 ) = 1
		 ORDER BY (
		   SELECT MAX(reviewed_at) FROM reviews r
		   WHERE r.card_id = c.id AND r.reviewed_at >= date('now')
		 ) ASC
		 LIMIT 1`)
	c, err := scanReviewCard(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return c, err
}

func (s *Store) peekDueCard(ctx context.Context) (*ReviewCard, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+reviewCardCols+` FROM cards
		 WHERE last_reviewed IS NOT NULL AND due_at <= datetime('now')
		 ORDER BY due_at ASC LIMIT 1`)
	c, err := scanReviewCard(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return c, err
}

func (s *Store) peekNewCard(ctx context.Context) (*ReviewCard, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+reviewCardCols+` FROM cards
		 WHERE last_reviewed IS NULL ORDER BY id ASC LIMIT 1`)
	c, err := scanReviewCard(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return c, err
}

// NextCardEarly returns the soonest-due card, ignoring whether its due_at has
// passed. Used by the "Review anyway" button on the all-caught-up empty state.
func (s *Store) NextCardEarly(ctx context.Context) (*ReviewCard, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+reviewCardCols+` FROM cards
		 ORDER BY (last_reviewed IS NULL) DESC, due_at ASC LIMIT 1`)
	c, err := scanReviewCard(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return c, err
}

// GetReviewCard fetches a single card by ID. Returns nil if not found.
func (s *Store) GetReviewCard(ctx context.Context, id int64) (*ReviewCard, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+reviewCardCols+` FROM cards WHERE id = ?`, id)
	c, err := scanReviewCard(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return c, err
}

// ApplyReview updates the card's SRS state and inserts a review log row,
// transactionally.
func (s *Store) ApplyReview(
	ctx context.Context,
	cardID int64,
	rating int,
	prevInterval int,
	newInterval int,
	prevEF float64,
	newEF float64,
	repetitions int,
	lapses int,
	dueAt time.Time,
	reviewedAt time.Time,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO reviews (card_id, rating, prev_interval, new_interval, prev_ef, new_ef, reviewed_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		cardID, rating, prevInterval, newInterval, prevEF, newEF,
		reviewedAt.UTC().Format("2006-01-02 15:04:05"),
	); err != nil {
		return fmt.Errorf("insert review: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE cards
		   SET ease_factor=?, interval_days=?, repetitions=?, lapses=?, due_at=?, last_reviewed=?
		 WHERE id=?`,
		newEF, newInterval, repetitions, lapses,
		dueAt.UTC().Format("2006-01-02 15:04:05"),
		reviewedAt.UTC().Format("2006-01-02 15:04:05"),
		cardID,
	); err != nil {
		return fmt.Errorf("update card: %w", err)
	}

	return tx.Commit()
}

func parseSQLiteTime(s string) (time.Time, error) {
	layouts := []string{
		"2006-01-02 15:04:05",
		time.RFC3339,
		"2006-01-02T15:04:05Z",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized time format: %q", s)
}

// ListVocab returns up to limit word/phrase/verb entries with an English
// translation, weakest first (most lapses, then fewest repetitions; ties are
// shuffled) so the words the learner struggles with come up most. Used to
// pick the practice vocabulary for the question answerer.
func (s *Store) ListVocab(ctx context.Context, limit int) ([]EntryRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.id, e.note_id, e.kind, e.swedish, e.swedish_raw, e.english,
		       e.suggested_cloze_word, e.grammar_note, e.typo_correction
		FROM entries e
		LEFT JOIN cards c ON c.entry_id = e.id
		WHERE e.kind IN ('word', 'phrase', 'verb') AND COALESCE(e.english, '') != ''
		GROUP BY e.id
		ORDER BY COALESCE(MAX(c.lapses), 0) DESC, COALESCE(MIN(c.repetitions), 0) ASC, RANDOM()
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list vocab: %w", err)
	}
	defer rows.Close()
	var out []EntryRow
	for rows.Next() {
		e, err := scanEntryRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
