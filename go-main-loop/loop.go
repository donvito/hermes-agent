// Package agentloop is a Go port of the Hermes agent main conversation loop
// (agent/conversation_loop.py:run_conversation, the loop documented in
// AGENTS.md). It reproduces the loop's control flow — iteration cap +
// iteration budget with a one-turn grace call, interrupt checks, tool-call
// dispatch with strict role alternation, error backfill for unanswered tool
// calls — against any OpenAI-compatible chat-completions endpoint.
//
// It deliberately ports the *loop*, not the whole agent: memory, skills,
// compression, provider failover, streaming, and session persistence stay in
// the Python core.
package agentloop

import (
	"context"
	"fmt"
	"sync/atomic"
)

// Exit reasons mirror the _turn_exit_reason diagnostics in the Python loop.
const (
	ExitTextResponse      = "text_response"
	ExitInterrupted       = "interrupted_by_user"
	ExitBudgetExhausted   = "budget_exhausted"
	ExitMaxIterations     = "max_iterations"
	ExitErrorNearMaxIters = "error_near_max_iterations"
	ExitContextCancelled  = "context_cancelled"
)

// StepInfo describes the tool calls (and their results) of the previous
// iteration, passed to StepCallback like the Python step_callback.
type StepInfo struct {
	Name      string
	Arguments string
	Result    string
}

// Agent runs conversations against a ChatClient with tools from a
// ToolRegistry. It is the minimal counterpart of AIAgent for the main loop.
type Agent struct {
	Client        ChatClient
	Model         string
	Tools         *ToolRegistry
	MaxIterations int              // per-turn API call cap (Python default: 90)
	Budget        *IterationBudget // cross-turn cap; defaults to MaxIterations

	// SystemPrompt is prepended once per conversation. It must stay
	// byte-stable for the life of a conversation (prompt caching is sacred).
	SystemPrompt string

	// StepCallback, when set, fires at the top of every iteration with the
	// 1-based API call number and the previous iteration's tool calls.
	StepCallback func(apiCall int, prevTools []StepInfo)

	// RefundOnlyTools lists tool names whose *exclusive* use in an
	// iteration refunds the budget (the execute_code rule in the Python
	// loop: cheap RPC-style calls shouldn't eat the budget).
	RefundOnlyTools map[string]bool

	interruptRequested atomic.Bool
	budgetGraceCall    atomic.Bool
}

// ConversationResult is the loop's return value, mirroring the dict shape
// run_conversation returns ("final_response", "api_calls", "messages",
// "completed", plus the exit-reason diagnostic).
type ConversationResult struct {
	FinalResponse string
	APICalls      int
	Messages      []Message
	Completed     bool
	Interrupted   bool
	ExitReason    string
}

// RequestInterrupt asks the loop to stop before its next API call (the
// equivalent of agent._interrupt_requested, e.g. user sent a new message).
func (a *Agent) RequestInterrupt() { a.interruptRequested.Store(true) }

// ArmGraceCall grants one more API call after the budget is exhausted, so
// the model can produce a closing answer instead of being cut off mid-work.
func (a *Agent) ArmGraceCall() { a.budgetGraceCall.Store(true) }

// RunConversation runs the main loop until the model returns a plain text
// response, the iteration cap or budget is hit, an interrupt arrives, or ctx
// is cancelled. history carries prior turns (without the system prompt).
func (a *Agent) RunConversation(ctx context.Context, userMessage string, history []Message) ConversationResult {
	if a.MaxIterations <= 0 {
		a.MaxIterations = 90
	}
	if a.Budget == nil {
		a.Budget = NewIterationBudget(a.MaxIterations)
	}
	if a.Tools == nil {
		a.Tools = NewToolRegistry()
	}
	a.interruptRequested.Store(false)

	messages := make([]Message, 0, len(history)+2)
	if a.SystemPrompt != "" {
		messages = append(messages, Message{Role: "system", Content: a.SystemPrompt})
	}
	messages = append(messages, history...)
	messages = append(messages, Message{Role: "user", Content: userMessage})

	toolSchemas := a.Tools.Schemas()

	apiCallCount := 0
	finalResponse := ""
	interrupted := false
	exitReason := ExitMaxIterations

	for (apiCallCount < a.MaxIterations && a.Budget.Remaining() > 0) || a.budgetGraceCall.Load() {
		// Check for interrupt request (e.g. user sent a new message).
		if a.interruptRequested.Load() {
			interrupted = true
			exitReason = ExitInterrupted
			break
		}
		if ctx.Err() != nil {
			interrupted = true
			exitReason = ExitContextCancelled
			break
		}

		apiCallCount++

		// Grace call: the budget is exhausted but the model gets one more
		// chance. Consume the flag so the loop exits after this iteration.
		if a.budgetGraceCall.Load() {
			a.budgetGraceCall.Store(false)
		} else if !a.Budget.Consume() {
			apiCallCount--
			exitReason = ExitBudgetExhausted
			break
		}

		if a.StepCallback != nil {
			a.StepCallback(apiCallCount, previousToolCalls(messages))
		}

		resp, err := a.Client.CreateChatCompletion(ctx, ChatRequest{
			Model:    a.Model,
			Messages: messages,
			Tools:    toolSchemas,
		})
		if err != nil {
			// If an assistant message with tool_calls was already appended,
			// the API expects a role="tool" result for every tool_call_id.
			// Fill in error results for any that weren't answered yet.
			errMsg := fmt.Sprintf("Error during API call #%d: %v", apiCallCount, err)
			messages = backfillUnansweredToolCalls(messages, errMsg)

			// Near the limit, break instead of looping on a failing call.
			if apiCallCount >= a.MaxIterations-1 {
				exitReason = ExitErrorNearMaxIters
				finalResponse = "I apologize, but I encountered repeated errors: " + errMsg
				// Append as assistant so history stays valid for resume
				// (avoids consecutive user messages).
				messages = append(messages, Message{Role: "assistant", Content: finalResponse})
				break
			}
			continue
		}

		assistantMsg := resp.Choices[0].Message
		assistantMsg.Role = "assistant"

		if len(assistantMsg.ToolCalls) > 0 {
			// Append the assistant tool-call turn BEFORE executing tools so
			// history always shows the exact block that ran, then answer
			// every tool_call_id in order (strict role alternation).
			messages = append(messages, assistantMsg)
			for _, tc := range assistantMsg.ToolCalls {
				result := a.Tools.Dispatch(ctx, tc)
				messages = append(messages, Message{
					Role:       "tool",
					Name:       tc.Function.Name,
					ToolCallID: tc.ID,
					Content:    result,
				})
			}

			// Refund the iteration if the ONLY tool(s) called are in the
			// refund set (the execute_code rule).
			if len(a.RefundOnlyTools) > 0 && allCallsInSet(assistantMsg.ToolCalls, a.RefundOnlyTools) {
				a.Budget.Refund()
			}
			continue
		}

		// No tool calls: this is the final response.
		finalResponse = assistantMsg.Content
		messages = append(messages, assistantMsg)
		exitReason = ExitTextResponse
		break
	}

	return ConversationResult{
		FinalResponse: finalResponse,
		APICalls:      apiCallCount,
		Messages:      messages,
		Completed:     exitReason == ExitTextResponse,
		Interrupted:   interrupted,
		ExitReason:    exitReason,
	}
}

// Chat is the simple interface: run a single-turn conversation and return
// just the final response (AIAgent.chat).
func (a *Agent) Chat(ctx context.Context, message string) string {
	return a.RunConversation(ctx, message, nil).FinalResponse
}

// previousToolCalls extracts the most recent assistant tool-call block and
// its results, matching the prev_tools payload built for step_callback.
func previousToolCalls(messages []Message) []StepInfo {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		resultsByID := map[string]string{}
		for _, tm := range messages[i+1:] {
			if tm.Role != "tool" {
				break
			}
			if tm.ToolCallID != "" {
				resultsByID[tm.ToolCallID] = tm.Content
			}
		}
		out := make([]StepInfo, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			out = append(out, StepInfo{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
				Result:    resultsByID[tc.ID],
			})
		}
		return out
	}
	return nil
}

// backfillUnansweredToolCalls appends error tool results for any tool_call_id
// in the last assistant tool-call block that has no role="tool" answer yet.
func backfillUnansweredToolCalls(messages []Message, errText string) []Message {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role == "tool" {
			continue
		}
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			answered := map[string]bool{}
			for _, later := range messages[i+1:] {
				if later.Role == "tool" {
					answered[later.ToolCallID] = true
				}
			}
			for _, tc := range m.ToolCalls {
				if !answered[tc.ID] {
					messages = append(messages, Message{
						Role:       "tool",
						Name:       tc.Function.Name,
						ToolCallID: tc.ID,
						Content:    "Error executing tool: " + errText,
					})
				}
			}
		}
		break
	}
	return messages
}

func allCallsInSet(calls []ToolCall, set map[string]bool) bool {
	for _, tc := range calls {
		if !set[tc.Function.Name] {
			return false
		}
	}
	return len(calls) > 0
}
