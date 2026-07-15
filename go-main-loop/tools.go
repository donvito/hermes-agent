package agentloop

import (
	"context"
	"encoding/json"
	"fmt"
)

// ToolHandler executes one tool call. args is the decoded JSON arguments
// object. Handlers must return a JSON string (the same contract as
// tools/registry.py); errors are wrapped into an error tool result by the
// registry so the model always receives a role="tool" reply.
type ToolHandler func(ctx context.Context, args map[string]any) (string, error)

// RegisteredTool pairs a schema (sent to the model on every call) with its
// handler.
type RegisteredTool struct {
	Name    string
	Schema  json.RawMessage // the "function" object of the tools array entry
	Handler ToolHandler
}

// ToolRegistry is a minimal port of tools/registry.py: it collects schemas,
// dispatches calls by name, and wraps failures so the loop never has to
// special-case a broken tool.
type ToolRegistry struct {
	tools  []RegisteredTool
	byName map[string]int
}

// NewToolRegistry creates an empty registry.
func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{byName: map[string]int{}}
}

// Register adds a tool. Registering the same name twice replaces the
// earlier entry (last-writer-wins, like the Python registry).
func (r *ToolRegistry) Register(t RegisteredTool) {
	if idx, ok := r.byName[t.Name]; ok {
		r.tools[idx] = t
		return
	}
	r.byName[t.Name] = len(r.tools)
	r.tools = append(r.tools, t)
}

// Schemas returns the "tools" array for the chat-completions request.
func (r *ToolRegistry) Schemas() []ToolSchema {
	out := make([]ToolSchema, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, ToolSchema{Type: "function", Function: t.Schema})
	}
	return out
}

// Dispatch runs one tool call and returns the content for its role="tool"
// message. It never returns an error to the loop — unknown tools, bad
// arguments, and handler failures all become error text the model can read
// and recover from (mirroring handle_function_call's error wrapping).
func (r *ToolRegistry) Dispatch(ctx context.Context, call ToolCall) string {
	idx, ok := r.byName[call.Function.Name]
	if !ok {
		return errorResult(fmt.Sprintf("unknown tool: %s", call.Function.Name))
	}

	args := map[string]any{}
	if raw := call.Function.Arguments; raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return errorResult(fmt.Sprintf("invalid tool arguments: %v", err))
		}
	}

	result, err := r.tools[idx].Handler(ctx, args)
	if err != nil {
		return errorResult(fmt.Sprintf("Error executing tool: %v", err))
	}
	return result
}

func errorResult(msg string) string {
	out, _ := json.Marshal(map[string]any{"success": false, "error": msg})
	return string(out)
}
