package llm

import (
	"context"
	"encoding/json"
	"testing"

	"swedishCards/internal/agent/agenttest"
)

func TestMentionsWord(t *testing.T) {
	for _, tc := range []struct {
		text, item string
		want       bool
	}{
		{"Jag letar efter ett nytt jobb.", "Att leta efter", true},
		{"Jag letade efter nyckeln.", "Att leta efter", true},
		{"Jag letar efter ett jobb.", "Att leta", true},
		{"Jag tar itu med det i morgon.", "Att ta itu med", true},
		{"Jag har en praktisk lösning.", "Praktiskt", true},
		{"Jag letar hos dig.", "Att leta efter", false}, // phrase broken up
		{"Det är bra.", "Att ta", false},                // short words match exactly
		{"Jag tar bussen.", "Att ta", true},
		{"Han tänker mycket.", "Att tälja", false},
	} {
		if got := mentionsWord(tc.text, tc.item); got != tc.want {
			t.Errorf("mentionsWord(%q, %q) = %v, want %v", tc.text, tc.item, got, tc.want)
		}
	}
}

func TestAnswerQuestions(t *testing.T) {
	vocab := []VocabItem{
		{ID: 1, Swedish: "Att leta efter", English: "to look for"},
		{ID: 2, Swedish: "Praktiskt", English: "practical"},
		{ID: 3, Swedish: "Frånkopplad", English: "disconnected"},
	}
	var gotPayload struct {
		Questions  []map[string]any
		Vocabulary []VocabItem
	}
	srv := agenttest.New(t, func(r agenttest.Request) any {
		if r.SchemaName() != "answerer" {
			t.Errorf("unexpected agent %q", r.SchemaName())
		}
		_ = json.Unmarshal([]byte(r.UserText()), &gotPayload)
		return agenttest.JSON("a", map[string]any{"answers": []map[string]any{
			// Out of order, and the model over-claims id 3: Go must ignore that.
			{"index": 1, "swedish": "Jag jobbar hemifrån.", "english": "I work from home.", "used_ids": []int{3}},
			{"index": 0, "swedish": "Jag letar efter ett praktiskt jobb.", "english": "I'm looking for a practical job.", "used_ids": []int{1, 2, 3}},
		}})
	})
	c, err := NewClient(context.Background(), "k", "m", Options{RequestOptions: srv.Options()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.AnswerQuestions(context.Background(), []string{"Vad gör du?", "Var jobbar du?"}, vocab)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotPayload.Questions) != 2 || len(gotPayload.Vocabulary) != 3 {
		t.Errorf("payload = %+v", gotPayload)
	}
	if len(res) != 2 || res[0].Question != "Vad gör du?" || res[1].Swedish != "Jag jobbar hemifrån." {
		t.Fatalf("res = %+v", res)
	}
	if len(res[0].Used) != 2 || res[0].Used[0].ID != 1 || res[0].Used[1].ID != 2 {
		t.Errorf("answer 0 used = %+v, want ids 1,2", res[0].Used)
	}
	if len(res[1].Used) != 0 {
		t.Errorf("answer 1 used = %+v, want none", res[1].Used)
	}
}

func TestAnswerQuestions_MissingAnswer(t *testing.T) {
	srv := agenttest.New(t, func(agenttest.Request) any {
		return agenttest.JSON("a", map[string]any{"answers": []map[string]any{
			{"index": 0, "swedish": "Ja.", "english": "Yes.", "used_ids": []int{}},
		}})
	})
	c, _ := NewClient(context.Background(), "k", "m", Options{RequestOptions: srv.Options()})
	if _, err := c.AnswerQuestions(context.Background(), []string{"a?", "b?"}, nil); err == nil {
		t.Fatal("want error when a question has no answer")
	}
}
