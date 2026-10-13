package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"swedishCards/internal/agent"
	"swedishCards/internal/agent/agenttest"
)

func TestRun_FunctionCallRoundTrip(t *testing.T) {
	var turn atomic.Int32
	srv := agenttest.New(t, func(r agenttest.Request) any {
		if turn.Add(1) == 1 {
			return agenttest.Call("resp_1", "call_1", "search_deck", `{"query":"leta"}`)
		}
		return agenttest.Text("resp_2", `{"ok":true}`)
	})
	runner := agent.NewRunner("k", "m", srv.Options()...)

	var gotArgs string
	a := &agent.Agent{
		Name:         "improver",
		Instructions: "be helpful",
		Schema:       agent.Obj(map[string]any{"ok": agent.Bool}),
		Tools: []agent.Tool{{
			Name:   "search_deck",
			Params: agent.Obj(map[string]any{"query": agent.Str}),
			Fn: func(_ context.Context, args json.RawMessage) (any, error) {
				gotArgs = string(args)
				return []string{"leta efter"}, nil
			},
		}},
	}
	out, err := agent.RunJSON[struct{ OK bool }](context.Background(), runner, a, agent.UserText("hi"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !out.OK {
		t.Errorf("decoded output = %+v", out)
	}
	if gotArgs != `{"query":"leta"}` {
		t.Errorf("tool args = %q", gotArgs)
	}

	reqs := srv.Requests()
	if len(reqs) != 2 {
		t.Fatalf("want 2 requests, got %d", len(reqs))
	}
	r1 := reqs[0]
	tools, _ := r1["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", r1["tools"])
	}
	tool := tools[0].(map[string]any)
	if tool["name"] != "search_deck" || tool["strict"] != true || tool["type"] != "function" {
		t.Errorf("tool def = %v", tool)
	}
	if r1.SchemaName() != "improver" || r1["instructions"] != "be helpful" || r1["store"] != true {
		t.Errorf("first request = %v", r1)
	}
	if r1.UserText() != "hi" {
		t.Errorf("user text = %q", r1.UserText())
	}

	r2 := reqs[1]
	if r2["previous_response_id"] != "resp_1" {
		t.Errorf("previous_response_id = %v", r2["previous_response_id"])
	}
	if r2["instructions"] != "be helpful" {
		t.Errorf("instructions not re-sent: %v", r2["instructions"])
	}
	in := r2.Input()
	if len(in) != 1 {
		t.Fatalf("second input = %v", in)
	}
	item := in[0].(map[string]any)
	if item["type"] != "function_call_output" || item["call_id"] != "call_1" || item["output"] != `["leta efter"]` {
		t.Errorf("function_call_output = %v", item)
	}
}

func TestRun_NoToolsNotStored(t *testing.T) {
	srv := agenttest.New(t, func(agenttest.Request) any { return agenttest.Text("r", "hello") })
	runner := agent.NewRunner("k", "m", srv.Options()...)
	out, err := runner.Run(context.Background(), &agent.Agent{Name: "plain"}, agent.UserText("x"))
	if err != nil || out != "hello" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	r := srv.Requests()[0]
	if r["store"] != false {
		t.Errorf("store = %v, want false", r["store"])
	}
	if _, ok := r["tools"]; ok {
		t.Errorf("unexpected tools: %v", r["tools"])
	}
	reasoning, _ := r["reasoning"].(map[string]any)
	if reasoning["effort"] != "low" {
		t.Errorf("reasoning = %v", r["reasoning"])
	}
}

func TestRun_ToolErrorAndUnknownToolGoBackToModel(t *testing.T) {
	var turn atomic.Int32
	srv := agenttest.New(t, func(agenttest.Request) any {
		switch turn.Add(1) {
		case 1:
			return agenttest.Call("r1", "c1", "broken", `{}`)
		case 2:
			return agenttest.Call("r2", "c2", "nope", `{}`)
		}
		return agenttest.Text("r3", "done")
	})
	runner := agent.NewRunner("k", "m", srv.Options()...)
	a := &agent.Agent{Name: "a", Tools: []agent.Tool{{
		Name:   "broken",
		Params: agent.Obj(map[string]any{}),
		Fn:     func(context.Context, json.RawMessage) (any, error) { return nil, errors.New("db down") },
	}}}
	if _, err := runner.Run(context.Background(), a, agent.UserText("x")); err != nil {
		t.Fatalf("run: %v", err)
	}
	reqs := srv.Requests()
	out2 := reqs[1].Input()[0].(map[string]any)["output"]
	out3 := reqs[2].Input()[0].(map[string]any)["output"]
	if out2 != `{"error":"db down"}` {
		t.Errorf("tool error output = %v", out2)
	}
	if out3 != `{"error":"unknown tool"}` {
		t.Errorf("unknown tool output = %v", out3)
	}
}

func TestRun_LastTurnForcesAnswer(t *testing.T) {
	srv := agenttest.New(t, func(r agenttest.Request) any {
		if r["tool_choice"] == "none" {
			return agenttest.Text("final", "ok")
		}
		return agenttest.Call("loop", "c", "t", `{}`)
	})
	runner := agent.NewRunner("k", "m", srv.Options()...)
	a := &agent.Agent{Name: "a", MaxTurns: 3, Tools: []agent.Tool{{
		Name: "t", Params: agent.Obj(map[string]any{}),
		Fn: func(context.Context, json.RawMessage) (any, error) { return "x", nil },
	}}}
	out, err := runner.Run(context.Background(), a, agent.UserText("x"))
	if err != nil || out != "ok" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if n := len(srv.Requests()); n != 3 {
		t.Errorf("requests = %d, want 3", n)
	}
}

func TestRun_IncompleteIsError(t *testing.T) {
	srv := agenttest.New(t, func(agenttest.Request) any { return agenttest.Incomplete("r") })
	runner := agent.NewRunner("k", "m", srv.Options()...)
	_, err := runner.Run(context.Background(), &agent.Agent{Name: "a"}, agent.UserText("x"))
	if err == nil || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_UserPartsMultimodal(t *testing.T) {
	srv := agenttest.New(t, func(agenttest.Request) any { return agenttest.Text("r", "ok") })
	runner := agent.NewRunner("k", "m", srv.Options()...)
	in := agent.UserParts(agent.TextPart("read"), agent.ImagePart("data:image/png;base64,AA=="), agent.FilePart("n.pdf", "data:application/pdf;base64,AA=="))
	if _, err := runner.Run(context.Background(), &agent.Agent{Name: "a"}, in); err != nil {
		t.Fatal(err)
	}
	content := srv.Requests()[0].Input()[0].(map[string]any)["content"].([]any)
	types := []string{}
	for _, c := range content {
		types = append(types, c.(map[string]any)["type"].(string))
	}
	if strings.Join(types, ",") != "input_text,input_image,input_file" {
		t.Errorf("content types = %v", types)
	}
}

func TestMap_OrderAndError(t *testing.T) {
	out, err := agent.Map(context.Background(), 2, []int{1, 2, 3, 4}, func(_ context.Context, v int) (int, error) {
		return v * 10, nil
	})
	if err != nil || len(out) != 4 || out[0] != 10 || out[3] != 40 {
		t.Fatalf("out=%v err=%v", out, err)
	}
	_, err = agent.Map(context.Background(), 2, []int{1, 2, 3}, func(_ context.Context, v int) (int, error) {
		if v == 2 {
			return 0, errors.New("boom")
		}
		return v, nil
	})
	if err == nil || err.Error() != "boom" {
		t.Errorf("err = %v", err)
	}
}
