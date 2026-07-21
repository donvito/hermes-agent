package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// scriptedClient returns pre-baked responses (or errors) in order.
type scriptedClient struct {
	steps    []func(req ChatRequest) (*ChatResponse, error)
	requests []ChatRequest
}

func (c *scriptedClient) CreateChatCompletion(_ context.Context, req ChatRequest) (*ChatResponse, error) {
	c.requests = append(c.requests, req)
	if len(c.steps) == 0 {
		return nil, errors.New("scriptedClient: no more steps")
	}
	step := c.steps[0]
	c.steps = c.steps[1:]
	return step(req)
}

func textResponse(content string) func(ChatRequest) (*ChatResponse, error) {
	return func(ChatRequest) (*ChatResponse, error) {
		var resp ChatResponse
		resp.Choices = append(resp.Choices, struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		}{Message: Message{Role: "assistant", Content: content}, FinishReason: "stop"})
		return &resp, nil
	}
}

func toolCallResponse(calls ...ToolCall) func(ChatRequest) (*ChatResponse, error) {
	return func(ChatRequest) (*ChatResponse, error) {
		var resp ChatResponse
		resp.Choices = append(resp.Choices, struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		}{Message: Message{Role: "assistant", ToolCalls: calls}, FinishReason: "tool_calls"})
		return &resp, nil
	}
}

func errResponse(err error) func(ChatRequest) (*ChatResponse, error) {
	return func(ChatRequest) (*ChatResponse, error) { return nil, err }
}

func echoRegistry(t *testing.T) *ToolRegistry {
	t.Helper()
	r := NewToolRegistry()
	r.Register(RegisteredTool{
		Name:   "echo",
		Schema: json.RawMessage(`{"name": "echo", "parameters": {"type": "object"}}`),
		Handler: func(_ context.Context, args map[string]any) (string, error) {
			out, _ := json.Marshal(map[string]any{"echo": args["text"]})
			return string(out), nil
		},
	})
	return r
}

func call(id, name, args string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: args}}
}

func TestToolCallRoundTripThenFinalResponse(t *testing.T) {
	client := &scriptedClient{steps: []func(ChatRequest) (*ChatResponse, error){
		toolCallResponse(call("tc1", "echo", `{"text":"hi"}`)),
		textResponse("done"),
	}}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 5, SystemPrompt: "sys"}

	res := agent.RunConversation(context.Background(), "hello", nil)

	if !res.Completed || res.FinalResponse != "done" {
		t.Fatalf("expected completed with 'done', got %+v", res)
	}
	if res.APICalls != 2 {
		t.Fatalf("expected 2 API calls, got %d", res.APICalls)
	}
	// system, user, assistant(tool_calls), tool, assistant(final)
	roles := messageRoles(res.Messages)
	want := []string{"system", "user", "assistant", "tool", "assistant"}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected roles: %v", roles)
	}
	toolMsg := res.Messages[3]
	if toolMsg.ToolCallID != "tc1" || !strings.Contains(toolMsg.Content, `"echo":"hi"`) {
		t.Fatalf("unexpected tool result message: %+v", toolMsg)
	}
	// The second request must include the tool result (role alternation kept).
	secondReq := client.requests[1]
	if secondReq.Messages[len(secondReq.Messages)-1].Role != "tool" {
		t.Fatalf("second request should end with the tool result")
	}
}

func TestUnknownToolBecomesErrorResult(t *testing.T) {
	client := &scriptedClient{steps: []func(ChatRequest) (*ChatResponse, error){
		toolCallResponse(call("tc1", "nope", `{}`)),
		textResponse("recovered"),
	}}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 5}

	res := agent.RunConversation(context.Background(), "hello", nil)
	if res.FinalResponse != "recovered" {
		t.Fatalf("expected recovery, got %+v", res)
	}
	toolMsg := res.Messages[2]
	if toolMsg.Role != "tool" || !strings.Contains(toolMsg.Content, "unknown tool") {
		t.Fatalf("expected unknown-tool error result, got %+v", toolMsg)
	}
}

func TestMaxIterationsStopsLoop(t *testing.T) {
	steps := make([]func(ChatRequest) (*ChatResponse, error), 0, 10)
	for range [10]struct{}{} {
		steps = append(steps, toolCallResponse(call("tc", "echo", `{}`)))
	}
	client := &scriptedClient{steps: steps}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 3}

	res := agent.RunConversation(context.Background(), "hello", nil)
	if res.Completed {
		t.Fatalf("should not complete")
	}
	if res.APICalls != 3 {
		t.Fatalf("expected exactly 3 API calls, got %d", res.APICalls)
	}
	if res.ExitReason != ExitMaxIterations {
		t.Fatalf("expected max_iterations exit, got %s", res.ExitReason)
	}
}

func TestBudgetExhaustionAndGraceCall(t *testing.T) {
	steps := make([]func(ChatRequest) (*ChatResponse, error), 0, 4)
	steps = append(steps,
		toolCallResponse(call("tc", "echo", `{}`)),
		toolCallResponse(call("tc", "echo", `{}`)),
		textResponse("grace answer"),
	)
	client := &scriptedClient{steps: steps}
	// Budget smaller than MaxIterations: budget wins.
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 10, Budget: NewIterationBudget(2)}

	// Without a grace call the loop stops after 2 iterations.
	res := agent.RunConversation(context.Background(), "hello", nil)
	if res.APICalls != 2 || res.ExitReason != ExitBudgetExhausted && res.ExitReason != ExitMaxIterations {
		t.Fatalf("expected budget stop after 2 calls, got %+v", res)
	}

	// Arming the grace call grants exactly one more iteration.
	agent.ArmGraceCall()
	res = agent.RunConversation(context.Background(), "hello again", nil)
	if res.FinalResponse != "grace answer" || res.APICalls != 1 {
		t.Fatalf("expected one grace call producing final answer, got %+v", res)
	}
}

func TestInterruptStopsBeforeNextCall(t *testing.T) {
	client := &scriptedClient{steps: []func(ChatRequest) (*ChatResponse, error){
		toolCallResponse(call("tc", "echo", `{}`)),
		textResponse("never reached"),
	}}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 5}
	agent.StepCallback = func(apiCall int, _ []StepInfo) {
		if apiCall == 1 {
			agent.RequestInterrupt()
		}
	}

	res := agent.RunConversation(context.Background(), "hello", nil)
	if !res.Interrupted || res.ExitReason != ExitInterrupted {
		t.Fatalf("expected interrupt exit, got %+v", res)
	}
	if res.APICalls != 1 {
		t.Fatalf("interrupt should stop before the second call, got %d calls", res.APICalls)
	}
}

func TestAPIErrorBackfillsUnansweredToolCalls(t *testing.T) {
	// First call returns tool calls; the tool executes; second call errors;
	// third call recovers. No unanswered tool_call_ids may remain after the
	// error, and the loop should keep going.
	client := &scriptedClient{steps: []func(ChatRequest) (*ChatResponse, error){
		toolCallResponse(call("tc1", "echo", `{}`), call("tc2", "echo", `{}`)),
		errResponse(errors.New("boom")),
		textResponse("ok after retry"),
	}}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 10}

	res := agent.RunConversation(context.Background(), "hello", nil)
	if res.FinalResponse != "ok after retry" {
		t.Fatalf("expected recovery after API error, got %+v", res)
	}
	// Every tool_call_id must have exactly one role="tool" answer.
	answers := map[string]int{}
	for _, m := range res.Messages {
		if m.Role == "tool" {
			answers[m.ToolCallID]++
		}
	}
	if answers["tc1"] != 1 || answers["tc2"] != 1 {
		t.Fatalf("expected exactly one answer per tool call, got %v", answers)
	}
}

func TestRepeatedErrorsNearLimitProduceApology(t *testing.T) {
	client := &scriptedClient{steps: []func(ChatRequest) (*ChatResponse, error){
		errResponse(errors.New("down")),
		errResponse(errors.New("down")),
	}}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 2}

	res := agent.RunConversation(context.Background(), "hello", nil)
	if res.ExitReason != ExitErrorNearMaxIters {
		t.Fatalf("expected error-near-limit exit, got %+v", res)
	}
	if !strings.Contains(res.FinalResponse, "repeated errors") {
		t.Fatalf("expected apology response, got %q", res.FinalResponse)
	}
	last := res.Messages[len(res.Messages)-1]
	if last.Role != "assistant" {
		t.Fatalf("apology must be appended as assistant to keep history valid, got %+v", last)
	}
}

func TestRefundOnlyToolsDontConsumeBudget(t *testing.T) {
	steps := []func(ChatRequest) (*ChatResponse, error){
		toolCallResponse(call("tc", "cheap", `{}`)),
		toolCallResponse(call("tc", "cheap", `{}`)),
		toolCallResponse(call("tc", "cheap", `{}`)),
		textResponse("done"),
	}
	client := &scriptedClient{steps: steps}
	r := NewToolRegistry()
	r.Register(RegisteredTool{
		Name:   "cheap",
		Schema: json.RawMessage(`{"name": "cheap", "parameters": {"type": "object"}}`),
		Handler: func(context.Context, map[string]any) (string, error) {
			return `{"success": true}`, nil
		},
	})
	// Budget of 2 would normally stop before the 4th call; refunds keep it alive.
	agent := &Agent{
		Client: client, Model: "test", Tools: r,
		MaxIterations: 10, Budget: NewIterationBudget(2),
		RefundOnlyTools: map[string]bool{"cheap": true},
	}

	res := agent.RunConversation(context.Background(), "hello", nil)
	if res.FinalResponse != "done" || res.APICalls != 4 {
		t.Fatalf("expected refunds to allow 4 calls, got %+v", res)
	}
}

func TestContextCancellationStopsLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &scriptedClient{steps: []func(ChatRequest) (*ChatResponse, error){
		toolCallResponse(call("tc", "echo", `{}`)),
		textResponse("never reached"),
	}}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 5}
	agent.StepCallback = func(apiCall int, _ []StepInfo) {
		if apiCall == 1 {
			cancel()
		}
	}

	res := agent.RunConversation(ctx, "hello", nil)
	if res.ExitReason != ExitContextCancelled {
		t.Fatalf("expected context cancellation exit, got %+v", res)
	}
}

func TestSystemPromptStaysFirstAndStable(t *testing.T) {
	client := &scriptedClient{steps: []func(ChatRequest) (*ChatResponse, error){
		toolCallResponse(call("tc", "echo", `{}`)),
		textResponse("done"),
	}}
	agent := &Agent{Client: client, Model: "test", Tools: echoRegistry(t), MaxIterations: 5, SystemPrompt: "stable prompt"}

	agent.RunConversation(context.Background(), "hello", nil)
	for i, req := range client.requests {
		if req.Messages[0].Role != "system" || req.Messages[0].Content != "stable prompt" {
			t.Fatalf("request %d: system prompt not byte-stable: %+v", i, req.Messages[0])
		}
	}
}

func messageRoles(msgs []Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Role
	}
	return out
}
