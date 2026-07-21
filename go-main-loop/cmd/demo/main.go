// Command demo runs the Go port of the Hermes main loop against any
// OpenAI-compatible endpoint, with two sample tools (terminal + read_file).
//
// Usage:
//
//	export OPENROUTER_API_KEY=...
//	go run ./cmd/demo -query "What OS is this? Check with a command."
//
// Flags mirror run_agent.py's entry point (-model, -base-url, -max-turns).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"time"

	agentloop "github.com/NousResearch/hermes-agent/go-main-loop"
)

func main() {
	query := flag.String("query", "Tell me what operating system this machine runs. Verify with a command.", "user query")
	model := flag.String("model", "anthropic/claude-sonnet-4.6", "model name (OpenRouter format: provider/model)")
	baseURL := flag.String("base-url", "https://openrouter.ai/api/v1", "OpenAI-compatible base URL")
	maxTurns := flag.Int("max-turns", 10, "maximum number of API call iterations")
	flag.Parse()

	apiKey := os.Getenv("OPENROUTER_API_KEY")
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "OPENROUTER_API_KEY is not set")
		os.Exit(1)
	}

	tools := agentloop.NewToolRegistry()
	registerTerminal(tools)
	registerReadFile(tools)

	agent := &agentloop.Agent{
		Client:        agentloop.NewOpenAIClient(*baseURL, apiKey),
		Model:         *model,
		Tools:         tools,
		MaxIterations: *maxTurns,
		SystemPrompt:  "You are a helpful assistant with terminal and file access. Use tools when they help, then answer concisely.",
		StepCallback: func(apiCall int, prevTools []agentloop.StepInfo) {
			for _, t := range prevTools {
				fmt.Printf("  tool %s(%s)\n", t.Name, truncate(t.Arguments, 80))
			}
			fmt.Printf("API call #%d...\n", apiCall)
		},
	}

	// Ctrl-C maps to the loop's interrupt request: finish the in-flight
	// iteration, then stop cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		agent.RequestInterrupt()
	}()

	result := agent.RunConversation(ctx, *query, nil)

	fmt.Println("\n==================================================")
	fmt.Printf("Completed: %v (exit: %s)\n", result.Completed, result.ExitReason)
	fmt.Printf("API calls: %d\n", result.APICalls)
	fmt.Printf("Messages:  %d\n", len(result.Messages))
	if result.FinalResponse != "" {
		fmt.Println("\nFINAL RESPONSE:")
		fmt.Println(result.FinalResponse)
	}
}

func registerTerminal(r *agentloop.ToolRegistry) {
	r.Register(agentloop.RegisteredTool{
		Name: "terminal",
		Schema: json.RawMessage(`{
			"name": "terminal",
			"description": "Run a shell command and return its output.",
			"parameters": {
				"type": "object",
				"properties": {
					"command": {"type": "string", "description": "The shell command to run."}
				},
				"required": ["command"]
			}
		}`),
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			command, _ := args["command"].(string)
			if command == "" {
				return "", fmt.Errorf("command is required")
			}
			cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			out, err := exec.CommandContext(cctx, "sh", "-c", command).CombinedOutput()
			result := map[string]any{"output": truncate(string(out), 20000)}
			if err != nil {
				result["error"] = err.Error()
			}
			encoded, _ := json.Marshal(result)
			return string(encoded), nil
		},
	})
}

func registerReadFile(r *agentloop.ToolRegistry) {
	r.Register(agentloop.RegisteredTool{
		Name: "read_file",
		Schema: json.RawMessage(`{
			"name": "read_file",
			"description": "Read a text file and return its contents.",
			"parameters": {
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Path of the file to read."}
				},
				"required": ["path"]
			}
		}`),
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			path, _ := args["path"].(string)
			if path == "" {
				return "", fmt.Errorf("path is required")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			encoded, _ := json.Marshal(map[string]any{"content": truncate(string(data), 40000)})
			return string(encoded), nil
		},
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
