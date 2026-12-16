package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"swedishCards/internal/agent/agenttest"
	"swedishCards/internal/llm"
)

func TestParseQuestions(t *testing.T) {
	got := parseQuestions("1. Vad heter du?\n\n  - Var bor du?  \n2) Hur mår du?\n")
	want := []string{"Vad heter du?", "Var bor du?", "Hur mår du?"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAnswersPost(t *testing.T) {
	srv := agenttest.New(t, func(agenttest.Request) any {
		return agenttest.JSON("a", map[string]any{"answers": []map[string]any{
			{"index": 0, "swedish": "Jag letar efter ett nytt jobb.", "english": "I am looking for a new job.", "used_ids": []int{}},
		}})
	})
	lc, err := llm.NewClient(context.Background(), "k", "m", llm.Options{RequestOptions: srv.Options()})
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := newImproveServer(t, lc) // deck has "Att leta efter"

	form := url.Values{"questions": {"Vad gör du just nu?"}}
	req := httptest.NewRequest(http.MethodPost, "/answers", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)

	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "Jag letar efter ett nytt jobb.") ||
		!strings.Contains(body, "Used <strong>1</strong> of <strong>1</strong>") {
		t.Errorf("status %d, body:\n%s", rec.Code, body)
	}
}
