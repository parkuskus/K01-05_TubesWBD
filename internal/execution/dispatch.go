package execution

import (
	"context"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

// ModeDispatchExecutor routes a plan to the executor for its declared mode.
type ModeDispatchExecutor struct {
	normal PlanExecutor
	batch  PlanExecutor
}

func NewModeDispatchExecutor(normal, batch PlanExecutor) *ModeDispatchExecutor {
	return &ModeDispatchExecutor{normal: normal, batch: batch}
}

func (e *ModeDispatchExecutor) ReconcileBeforeRevalidate(
	ctx context.Context,
	lock *TargetSessionLock,
	job jobs.Job,
) (ReconcileResult, error) {
	if e != nil {
		if b, ok := e.batch.(*BatchExecutor); ok && b != nil && b.gates != nil {
			return ReconcileUnknownExecution(ctx, lock, b.gates, job)
		}
	}
	return ReconcileUnknownExecution(ctx, lock, nil, job)
}

func (e *OrdinaryExecutor) ReconcileBeforeRevalidate(
	ctx context.Context,
	lock *TargetSessionLock,
	job jobs.Job,
) (ReconcileResult, error) {
	return ReconcileUnknownExecution(ctx, lock, nil, job)
}

func (e *BatchExecutor) ReconcileBeforeRevalidate(
	ctx context.Context,
	lock *TargetSessionLock,
	job jobs.Job,
) (ReconcileResult, error) {
	var gates GateStore
	if e != nil {
		gates = e.gates
	}
	return ReconcileUnknownExecution(ctx, lock, gates, job)
}

func (e *ModeDispatchExecutor) Execute(ctx context.Context, env ExecutionEnv) (ExecutionResult, error) {
	var executor PlanExecutor
	switch env.Claimed.Job.Plan.Mode {
	case contracts.ModeNormal:
		executor = e.normal
	case contracts.ModeBatch:
		executor = e.batch
	default:
		return ExecutionResult{JobStatus: contracts.JobStatusFailed, AttemptStatus: contracts.AttemptStatusRolledBack, ErrorCode: "INVALID_MODE", ErrorMessage: contracts.ErrInvalidExecutionPlan.Error()}, nil
	}
	if executor == nil {
		return ExecutionResult{JobStatus: contracts.JobStatusFailed, AttemptStatus: contracts.AttemptStatusRolledBack, ErrorCode: "EXECUTOR_UNAVAILABLE", ErrorMessage: "plan executor is not configured"}, nil
	}
	return executor.Execute(ctx, env)
}
