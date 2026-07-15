# Go Port of the Hermes Main Loop

A dependency-free Go port of the Hermes agent **main conversation loop**
(`agent/conversation_loop.py::run_conversation`, the loop documented in
`AGENTS.md`). It reproduces the loop's control flow against any
OpenAI-compatible chat-completions endpoint, using only the Go standard
library.

This ports the *loop*, not the whole agent. Memory, skills, compression,
provider failover, streaming, session persistence, and the gateway all stay
in the Python core — this module is a reference implementation of the
control flow at the center of `run_conversation()`.

## What is ported

| Python (agent core) | Go (this module) |
| --- | --- |
| `run_conversation()` main `while` loop | `Agent.RunConversation()` (`loop.go`) |
| `max_iterations` cap + `IterationBudget` | `Agent.MaxIterations` + `IterationBudget` (`budget.go`) |
| `_budget_grace_call` one-more-chance flag | `Agent.ArmGraceCall()` |
| `_interrupt_requested` check per iteration | `Agent.RequestInterrupt()` (+ `context.Context` cancellation) |
| `step_callback(api_call_count, prev_tools)` | `Agent.StepCallback` |
| `execute_code` iteration refund | `Agent.RefundOnlyTools` |
| Tool dispatch via `tools/registry.py` | `ToolRegistry` (`tools.go`) — handlers return JSON strings |
| Error backfill for unanswered `tool_call_id`s | `backfillUnansweredToolCalls()` |
| "repeated errors" apology near the iteration limit | same, appended as an `assistant` message |
| `AIAgent.chat()` | `Agent.Chat()` |
| Result dict (`final_response`, `api_calls`, `messages`, `completed`) | `ConversationResult` |

Invariants preserved from the Python loop:

- **Strict role alternation** — the assistant tool-call message is appended
  before any tool runs, every `tool_call_id` gets exactly one `role="tool"`
  answer (including on API errors), and error terminations append an
  `assistant` message so history stays resumable.
- **Byte-stable system prompt** — the system prompt is set once per
  conversation and never rebuilt mid-loop (prompt caching is sacred).

## Layout

```
go-main-loop/
├── loop.go        # Agent + RunConversation — the main loop
├── budget.go      # IterationBudget (port of agent/iteration_budget.py)
├── tools.go       # ToolRegistry (minimal port of tools/registry.py)
├── client.go      # OpenAI-compatible /chat/completions client (net/http)
├── messages.go    # Message / ToolCall / request / response types
├── loop_test.go   # Behavior tests against a scripted fake client
└── cmd/demo/      # Runnable demo with terminal + read_file sample tools
```

## Run the tests

```bash
cd go-main-loop
go test ./...
```

The tests exercise the loop against a scripted fake client: tool round-trips,
unknown-tool recovery, iteration cap, budget exhaustion + grace call,
interrupts, context cancellation, API-error backfill, refund-only tools, and
system-prompt stability.

## Run the demo

```bash
cd go-main-loop
export OPENROUTER_API_KEY=...
go run ./cmd/demo -query "What OS is this? Check with a command."
```

Flags mirror `run_agent.py`'s entry point: `-model` (OpenRouter
`provider/model` format), `-base-url`, `-max-turns`. Ctrl-C maps to the
loop's interrupt request. The demo registers two sample tools (`terminal`,
`read_file`); register your own with `ToolRegistry.Register` — handlers
follow the same contract as the Python registry (return a JSON string).

## Using the package

```go
agent := &agentloop.Agent{
    Client:        agentloop.NewOpenAIClient("https://openrouter.ai/api/v1", apiKey),
    Model:         "anthropic/claude-sonnet-4.6",
    Tools:         tools,
    MaxIterations: 90,
    SystemPrompt:  "You are a helpful assistant.",
}
result := agent.RunConversation(ctx, "user question", nil)
fmt.Println(result.FinalResponse)
```
