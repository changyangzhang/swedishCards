package llm

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"

	"github.com/openai/openai-go/v3/responses"

	"swedishCards/internal/agent"
	"swedishCards/internal/model"
	"swedishCards/internal/parser"
)

// Import workflow:
//
//	notes/file ─▶ chunk ─▶ [Extractor ×N, parallel] ─▶ merge/dedupe/filter (Go)
//	           ─▶ [Enricher batches, parallel] ─▶ validate (Go) ─▶ repair failures
//	           ─▶ ParseResult

// ParsedAndEnrichedEntry is one row in ParseResult.Entries — parsed from raw
// notes AND filled in with translation/grammar/typo data.
type ParsedAndEnrichedEntry struct {
	Swedish            string
	Kind               string
	English            string
	SuggestedClozeWord *string
	GrammarNote        *string
	TypoCorrection     *string
}

// ParseExampleSentence references its parent by index into
// ParseResult.Entries.
type ParseExampleSentence struct {
	SourceIndex int
	Swedish     string
	English     string
	TargetWord  string
}

// ParseResult is what ParseAndEnrich / ParseAndEnrichFile return.
type ParseResult struct {
	Entries          []ParsedAndEnrichedEntry
	ExampleSentences []ParseExampleSentence
}

type extractedItem struct {
	Swedish      string `json:"swedish"`
	Kind         string `json:"kind"`
	NotesEnglish string `json:"notes_english"` // null decodes to ""
	Context      string `json:"context"`
}

// ParseAndEnrich turns free-form Swedish lesson notes into enriched entries.
// Handles inputs the heuristic parser can't: section headers, tables,
// parenthetical context, bare Swedish phrases without "=" separators.
func (c *Client) ParseAndEnrich(ctx context.Context, rawText string) (*ParseResult, error) {
	if strings.TrimSpace(rawText) == "" {
		return &ParseResult{}, nil
	}
	chunks := splitForImport(rawText, importChunkChars)
	extracted, err := agent.Map(ctx, parallelCalls, chunks, func(ctx context.Context, chunk string) ([]extractedItem, error) {
		return c.extract(ctx, agent.UserText(chunk))
	})
	if err != nil {
		return nil, err
	}
	var all []extractedItem
	for _, items := range extracted {
		all = append(all, items...)
	}
	return c.enrichExtracted(ctx, all)
}

// ParseAndEnrichFile reads an uploaded image or PDF with the extractor's
// multimodal input (no separate OCR step), then enriches like ParseAndEnrich.
//
// Supported mime types: image/png, image/jpeg, image/webp, image/heic,
// image/heif, application/pdf. For text/plain, callers should hand the bytes
// to ParseAndEnrich(string(bytes)) instead — that's strictly cheaper.
func (c *Client) ParseAndEnrichFile(ctx context.Context, data []byte, mimeType string) (*ParseResult, error) {
	if len(data) == 0 {
		return &ParseResult{}, nil
	}
	dataURI := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
	media := agent.ImagePart(dataURI)
	if mimeType == "application/pdf" {
		media = agent.FilePart("notes.pdf", dataURI)
	}
	items, err := c.extract(ctx, agent.UserParts(
		agent.TextPart("These are the learner's Swedish lesson notes (image or PDF). Read the content carefully and extract Swedish vocabulary items per the system instructions."),
		media,
	))
	if err != nil {
		return nil, err
	}
	return c.enrichExtracted(ctx, items)
}

func (c *Client) extract(ctx context.Context, input responses.ResponseInputParam) ([]extractedItem, error) {
	out, err := agent.RunJSON[struct {
		Items []extractedItem `json:"items"`
	}](ctx, c.run, extractorAgent, input)
	if err != nil {
		return nil, fmt.Errorf("extract: %w", err)
	}
	return out.Items, nil
}

// enrichExtracted dedupes and filters extractor output, runs the enricher
// (with validation + repair), and maps everything to a ParseResult.
func (c *Client) enrichExtracted(ctx context.Context, items []extractedItem) (*ParseResult, error) {
	items = mergeExtracted(items)
	if len(items) == 0 {
		return &ParseResult{}, nil
	}
	inputs := make([]enrichInput, len(items))
	for i, it := range items {
		inputs[i] = enrichInput{
			Index:        i,
			Kind:         it.Kind,
			Swedish:      it.Swedish,
			NotesEnglish: it.NotesEnglish,
			Context:      it.Context,
		}
	}
	enriched, err := c.enrichItems(ctx, inputs)
	if err != nil {
		return nil, err
	}

	res := &ParseResult{}
	for i, it := range items {
		en := enriched[i]
		res.Entries = append(res.Entries, ParsedAndEnrichedEntry{
			Swedish:            it.Swedish,
			Kind:               it.Kind,
			English:            en.English,
			SuggestedClozeWord: en.ClozeWord,
			GrammarNote:        en.GrammarNote,
			TypoCorrection:     en.TypoCorrection,
		})
		if en.Example != nil {
			res.ExampleSentences = append(res.ExampleSentences, ParseExampleSentence{
				SourceIndex: i,
				Swedish:     en.Example.Swedish,
				English:     en.Example.English,
				TargetWord:  en.Example.TargetWord,
			})
		}
	}
	return res, nil
}

// mergeExtracted drops empty/unknown/over-long items and dedupes on the
// canonical Swedish form (the same key the store hashes on), keeping the
// first occurrence but borrowing a later one's notes_english if it had none.
func mergeExtracted(items []extractedItem) []extractedItem {
	out := make([]extractedItem, 0, len(items))
	seen := make(map[string]int, len(items))
	for _, it := range items {
		it.Swedish = strings.TrimSpace(it.Swedish)
		switch it.Kind {
		case "word", "phrase", "verb", "sentence":
		default:
			continue
		}
		if it.Swedish == "" {
			continue
		}
		if tooLongForCard(it.Swedish, it.Kind) {
			slog.Info("extractor: dropping over-long item", "swedish", it.Swedish)
			continue
		}
		key := parser.Canonical(it.Swedish, model.Kind(it.Kind))
		if j, dup := seen[key]; dup {
			if out[j].NotesEnglish == "" {
				out[j].NotesEnglish = it.NotesEnglish
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, it)
	}
	return out
}

// importChunkChars is the target max size of each extractor chunk for large
// text imports. Chunks are extracted in parallel.
const importChunkChars = 4000

// splitForImport breaks rawText into line-aligned chunks of at most maxChars.
// Splitting only ever happens on newline boundaries so a vocab entry is never
// cut in half. Returns a single chunk when the text already fits.
func splitForImport(rawText string, maxChars int) []string {
	if len(rawText) <= maxChars {
		return []string{rawText}
	}
	var chunks []string
	var b strings.Builder
	for _, line := range strings.SplitAfter(rawText, "\n") {
		// A single monster line longer than maxChars gets its own chunk rather
		// than being split mid-content — the model handles it, and it keeps the
		// entry intact.
		if b.Len() > 0 && b.Len()+len(line) > maxChars {
			chunks = append(chunks, b.String())
			b.Reset()
		}
		b.WriteString(line)
	}
	if b.Len() > 0 {
		chunks = append(chunks, b.String())
	}
	return chunks
}
