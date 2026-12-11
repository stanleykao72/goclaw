package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

// Pipeline orchestrates stage execution for a single agent run.
type Pipeline struct {
	setup     []Stage // runs once before iteration loop
	iteration []Stage // runs per iteration
	finalize  []Stage // runs once after loop

	Deps PipelineDeps
}

// NewPipeline creates a pipeline from explicit stage lists.
func NewPipeline(setup, iteration, finalize []Stage, deps PipelineDeps) *Pipeline {
	return &Pipeline{
		setup:     setup,
		iteration: iteration,
		finalize:  finalize,
		Deps:      deps,
	}
}

// NewDefaultPipeline creates the standard 8-stage pipeline.
// Setup: [ContextStage]. Iteration: [PruneStage, ThinkStage, ToolStage, ObserveStage, CheckpointStage].
// Finalize: [FinalizeStage].
func NewDefaultPipeline(deps PipelineDeps) *Pipeline {
	d := &deps
	memFlush := NewMemoryFlushStage(d)

	setup := []Stage{
		NewContextStage(d),
	}
	iteration := []Stage{
		NewPruneStage(d, memFlush),
		NewThinkStage(d),
		NewToolStage(d),
		NewObserveStage(d),
		NewCheckpointStage(d),
	}
	finalize := []Stage{
		NewFinalizeStage(d),
	}
	return NewPipeline(setup, iteration, finalize, deps)
}

// budgetStopNote is the assistant-visible closing message stored when the usage
// cap stops a turn after tools already ran. It becomes part of the history the
// next turn (API, or the CLI's cold-session preamble) is built from.
const budgetStopNote = "[Interrupted] This turn was cut off because the monthly usage quota ran out. " +
	"Tools already executed in this turn are recorded above and the reply was not completed. " +
	"Check those results before repeating any action."

// persistOnBudgetStop saves the turn so far when an iteration stage fails with
// providers.MidTurnBudgetError. Without it the tool results are lost: the
// checkpoint stage only flushes every Nth iteration and an iteration error
// returns before FinalizeStage. Every other error keeps its old behaviour.
func (p *Pipeline) persistOnBudgetStop(ctx context.Context, state *RunState, err error) {
	var mid *providers.MidTurnBudgetError
	if !errors.As(err, &mid) || p.Deps.FlushMessages == nil || state.Messages == nil {
		return
	}
	state.Messages.AppendPending(providers.Message{Role: "assistant", Content: budgetStopNote})
	// History length before the flush: FlushPending moves the pending messages
	// into history, so counting after would count them twice (as FinalizeStage
	// does, msgCount = history before flush + persisted pending).
	historyCount := len(state.Messages.History())
	pending := persistableMessages(state.Messages.FlushPending())
	if len(pending) == 0 {
		return
	}
	// Background context: the run may already be cancelled.
	bgCtx := context.WithoutCancel(ctx)
	if ferr := p.Deps.FlushMessages(bgCtx, state.Input.SessionKey, pending); ferr != nil {
		slog.Warn("budget stop flush failed", "err", ferr)
	}
	// FlushMessages only reaches the session cache; UpdateMetadata is what
	// writes the session to the DB (as FinalizeStage does on a normal finish).
	// Without it a restart or another replica would not see this turn.
	if p.Deps.UpdateMetadata != nil {
		msgCount := historyCount + len(pending)
		if merr := p.Deps.UpdateMetadata(bgCtx, state.Input.SessionKey, state.Think.TotalUsage, state.Think.LastUsage, msgCount); merr != nil {
			slog.Warn("budget stop session save failed", "err", merr)
		}
	}
	// Now that the turn is saved: a run of the same session that started after
	// the provider's own reset may have left a warm session without this turn.
	if p.Deps.AfterBudgetStop != nil {
		p.Deps.AfterBudgetStop(bgCtx, state)
	}
}

// Run executes the full pipeline for a single agent run.
func (p *Pipeline) Run(ctx context.Context, state *RunState) (*RunResult, error) {
	start := time.Now()

	// 1. Setup (once)
	for _, stage := range p.setup {
		if err := stage.Execute(ctx, state); err != nil {
			return nil, fmt.Errorf("setup %s: %w", stage.Name(), err)
		}
	}
	// Propagate enriched context from setup stages (ContextStage injects agent/user/workspace values).
	if state.Ctx != nil {
		ctx = state.Ctx
	}

	// 2. Iteration loop
	// BreakLoop: complete all remaining stages in this iteration (ObserveStage must
	// capture FinalContent), then exit the outer loop.
	// AbortRun: exit inner loop immediately (unrecoverable, e.g. truncation retries exhausted).
	for state.Iteration = 0; state.Iteration < p.Deps.Config.MaxIterations; state.Iteration++ {
		for _, stage := range p.iteration {
			if err := stage.Execute(ctx, state); err != nil {
				p.persistOnBudgetStop(ctx, state, err)
				return nil, fmt.Errorf("iter %d %s: %w", state.Iteration, stage.Name(), err)
			}
			// AbortRun exits inner loop immediately — skip remaining stages.
			if swr, ok := stage.(StageWithResult); ok && swr.Result() == AbortRun {
				state.ExitCode = AbortRun
				break
			}
		}

		// Check exit after all stages (or after AbortRun broke early).
		if state.ExitCode == AbortRun {
			break
		}
		for _, stage := range p.iteration {
			if swr, ok := stage.(StageWithResult); ok && swr.Result() == BreakLoop {
				state.ExitCode = BreakLoop
				break
			}
		}
		if state.ExitCode == BreakLoop {
			if state.Observe.ContinueAfterFinal {
				state.Observe.ContinueAfterFinal = false
				state.ExitCode = Continue
				continue
			}
			break
		}
		if ctx.Err() != nil {
			state.ExitCode = AbortRun
			break
		}
	}

	// 3. Finalize (once, errors logged not fatal).
	// Use background context so finalize stages can persist state even after cancellation.
	finalizeCtx := context.WithoutCancel(ctx)
	for _, stage := range p.finalize {
		if err := stage.Execute(finalizeCtx, state); err != nil {
			slog.Warn("finalize stage error", "stage", stage.Name(), "err", err)
		}
	}

	result := state.BuildResult()
	result.Duration = time.Since(start)
	if result.Duration <= 0 {
		result.Duration = time.Nanosecond
	}
	return result, nil
}
