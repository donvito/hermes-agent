package agentloop

import "sync"

// IterationBudget is a thread-safe consume/refund counter — a direct port of
// agent/iteration_budget.py. Each agent (parent or subagent) holds its own
// budget; execute_code-style iterations can be refunded so they don't eat
// into it.
type IterationBudget struct {
	maxTotal int
	used     int
	mu       sync.Mutex
}

// NewIterationBudget creates a budget capped at maxTotal iterations.
func NewIterationBudget(maxTotal int) *IterationBudget {
	return &IterationBudget{maxTotal: maxTotal}
}

// Consume tries to consume one iteration. Returns true if allowed.
func (b *IterationBudget) Consume() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.maxTotal {
		return false
	}
	b.used++
	return true
}

// Refund gives back one iteration.
func (b *IterationBudget) Refund() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used > 0 {
		b.used--
	}
}

// Used returns the number of consumed iterations.
func (b *IterationBudget) Used() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Remaining returns the number of iterations left (never negative).
func (b *IterationBudget) Remaining() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.maxTotal - b.used; r > 0 {
		return r
	}
	return 0
}

// MaxTotal returns the budget cap.
func (b *IterationBudget) MaxTotal() int {
	return b.maxTotal
}
