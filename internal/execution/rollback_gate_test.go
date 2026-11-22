package execution

import (
	"context"
	"testing"

	"if3110.local/db-platform/internal/contracts"
)

func TestRollbackRetryOnlyEntersItsOwnPartiallyRevertedHead(t *testing.T) {
	for _, scenario := range []string{"own_reverse", "partial_gate", "unknown_gate", "foreign_gate", "foreign_head", "foreign_origin"} {
		t.Run(scenario, func(t *testing.T) {
			plan := sampleBatchPlan(contracts.DirectionRollback)
			plan.ExpectedActiveHead = plan.OriginExecutionID
			head := contracts.ActiveHeadState{ExecutionID: plan.OriginExecutionID, UnresolvedExecutionID: plan.OriginExecutionID, UnresolvedReason: contracts.GateReasonPartiallyReverted}
			switch scenario {
			case "partial_gate":
				head.UnresolvedReason = contracts.GateReasonPartial
			case "unknown_gate":
				head.UnresolvedReason = contracts.GateReasonUnknown
			case "foreign_gate":
				head.UnresolvedExecutionID = "another-origin"
			case "foreign_head":
				head.ExecutionID = "another-head"
			case "foreign_origin":
				plan.OriginExecutionID = "another-origin"
			}
			plan.PlanChecksum = plan.ComputeChecksum()
			worker := &Worker{cfg: WorkerConfig{HeadReader: TargetHeadReader{}}}
			_, _, _, rejected := worker.revalidateUnderLock(context.Background(), plan, head)
			if rejected != (scenario != "own_reverse") {
				t.Fatalf("worker accepted wrong reverse gate: rejected=%t", rejected)
			}
			gates := newMemoryGateStore()
			if err := gates.SetGate(context.Background(), plan.TargetDatabaseID, head.UnresolvedExecutionID, "rollback-job", head.UnresolvedReason, ""); err != nil {
				t.Fatal(err)
			}
			err := NewPlatformRevalidator(nil, nil, gates).Revalidate(context.Background(), plan, head)
			if (err != nil) != (scenario != "own_reverse") {
				t.Fatalf("platform revalidator accepted wrong reverse gate: %v", err)
			}
		})
	}
}
