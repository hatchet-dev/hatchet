//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/worker"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

const (
	sleepTime            = 5
	replayResetSleepTime = 3
	eventKey             = "durable-example:event"
	evictionTTLSeconds   = 5
	longSleepSeconds     = 15
	evictionEventKey     = "durable-eviction:event"
	lookbackEventKey     = "durable-lookback:event"
	lookbackKey1         = "durable-lookback:key1"
	lookbackKey2         = "durable-lookback:key2"
	lookbackWindow       = time.Minute
)

// --- Durable test workflows ---

type AwaitedEvent struct {
	ID string `json:"id"`
}

type EventLookbackInput struct {
	Scope string `json:"scope"`
}

type LookbackEvent struct {
	Order string `json:"order"`
}

type DurableBulkSpawnInput struct {
	N int `json:"n"`
}

type NonDeterminismOutput struct {
	AttemptNumber          int  `json:"attempt_number"`
	SleepTime              int  `json:"sleep_time"`
	NonDeterminismDetected bool `json:"non_determinism_detected"`
	NodeID                 *int `json:"node_id,omitempty"`
}

type ReplayResetResponse struct {
	Sleep1Duration float64 `json:"sleep_1_duration"`
	Sleep2Duration float64 `json:"sleep_2_duration"`
	Sleep3Duration float64 `json:"sleep_3_duration"`
}

type MemoInput struct {
	Message string `json:"message"`
}

type SleepResult struct {
	Message  string  `json:"message"`
	Duration float64 `json:"duration"`
}

type EmptyInput struct{}

type ErrorRaisingInput struct {
	ErrorMessage string `json:"error_message"`
}

// interruptCauses maps a task run's external ID to the context.Cause its handler saw
// when a durable wait was interrupted, so tests can check cancellation vs eviction.
var interruptCauses sync.Map

type triggerContextE2EInput struct {
	Mode string `json:"mode"`
}

type triggerContextE2EResult struct {
	runIDs    []string
	spawnErr  error
	resultErr error
	parentErr error
}

var triggerContextE2EResults sync.Map

func recordInterruptCause(ctx hatchet.Context) {
	interruptCauses.Store(ctx.StepRunId(), context.Cause(ctx))
}

// Durable test workflow definitions and worker tasks
var (
	testDurableWorkflow              *hatchet.Workflow
	testDurableTask                  *hatchet.Task
	testWaitForOrGroup1              *hatchet.Task
	testWaitForOrGroup2              *hatchet.Task
	testWaitForSleepTwice            *hatchet.StandaloneTask
	testEventLookback                *hatchet.StandaloneTask
	testOrEventLookback              *hatchet.StandaloneTask
	testTwoEventsLookback            *hatchet.StandaloneTask
	testSpawnChildTask               *hatchet.StandaloneTask
	testDurableWithSpawn             *hatchet.StandaloneTask
	testDurableWithBulkSpawn         *hatchet.StandaloneTask
	testErrorRaisingTask             *hatchet.StandaloneTask
	testErrorRaisingDurableParent    *hatchet.StandaloneTask
	testDurableWithLoopSpawn         *hatchet.StandaloneTask
	testDurableSleepEventSpawn       *hatchet.StandaloneTask
	testDurableNonDeterminism        *hatchet.StandaloneTask
	testDurableReplayReset           *hatchet.StandaloneTask
	testMemoTask                     *hatchet.StandaloneTask
	testMemoNowCaching               *hatchet.StandaloneTask
	testDurableSpawnDAG              *hatchet.StandaloneTask
	testDagChildWorkflow             *hatchet.Workflow
	testEvictableSleep               *hatchet.StandaloneTask
	testEvictableWaitForEvent        *hatchet.StandaloneTask
	testEvictableChildSpawn          *hatchet.StandaloneTask
	testEvictableChildBulkSpawn      *hatchet.StandaloneTask
	testMultipleEviction             *hatchet.StandaloneTask
	testCapacityEvictableSleep       *hatchet.StandaloneTask
	testNonEvictableSleep            *hatchet.StandaloneTask
	testEvictionChildTask            *hatchet.StandaloneTask
	testEvictionBulkChildTask        *hatchet.StandaloneTask
	testDurableTriggerCtxAfterCancel *hatchet.StandaloneTask

	// dag payload propagation test workflow
	testDAGPayloadWorkflow *hatchet.Workflow
	testDAGPayloadStepA    *hatchet.Task
)

func registerAllWorkflows(client *hatchet.Client) {
	evictionPolicy := &hatchet.EvictionPolicy{
		TTL:                   5 * time.Second,
		AllowCapacityEviction: true,
		Priority:              0,
	}

	capacityEvictionPolicy := &hatchet.EvictionPolicy{
		AllowCapacityEviction: true,
		Priority:              0,
	}

	nonEvictablePolicy := &hatchet.EvictionPolicy{
		AllowCapacityEviction: false,
		Priority:              0,
	}

	// --- DAG child workflow for spawn DAG test ---
	testDagChildWorkflow = client.NewWorkflow("dag-child-workflow")

	dagChild1 := testDagChildWorkflow.NewTask("dag-child-1", func(ctx hatchet.Context, input EmptyInput) (map[string]string, error) {
		time.Sleep(1 * time.Second)
		return map[string]string{"result": "child1"}, nil
	})

	testDagChildWorkflow.NewTask("dag-child-2", func(ctx hatchet.Context, input EmptyInput) (map[string]string, error) {
		time.Sleep(5 * time.Second)
		return map[string]string{"result": "child2"}, nil
	}, hatchet.WithParents(dagChild1))

	// --- Durable workflow with mixed tasks ---
	testDurableWorkflow = client.NewWorkflow("DurableWorkflow")

	testDurableWorkflow.NewTask("ephemeral_task", func(ctx hatchet.Context, input EmptyInput) (any, error) {
		return nil, nil
	})

	testDurableTask = testDurableWorkflow.NewDurableTask("durable_task", func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
		_, err := ctx.SleepFor(time.Duration(sleepTime) * time.Second)
		if err != nil {
			return nil, err
		}

		event, err := ctx.WaitForEvent(eventKey, "true")
		if err != nil {
			return nil, err
		}

		var evtData AwaitedEvent
		if err := event.Unmarshal(&evtData); err != nil {
			evtData = AwaitedEvent{ID: ""}
		}

		return map[string]any{
			"status":                 "success",
			"event_id":               evtData.ID,
			"sleep_duration_seconds": sleepTime,
		}, nil
	})

	testWaitForOrGroup1 = testDurableWorkflow.NewDurableTask("wait_for_or_group_1", func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
		start := time.Now()
		waitResult, err := ctx.WaitFor(
			hatchet.OrCondition(
				hatchet.SleepCondition(time.Duration(sleepTime)*time.Second),
				hatchet.UserEventCondition(eventKey, ""),
			),
		)
		if err != nil {
			return nil, err
		}

		key, eventID := extractWaitResult(waitResult)
		return map[string]any{
			"runtime":  time.Since(start).Seconds(),
			"key":      key,
			"event_id": eventID,
		}, nil
	})

	testWaitForOrGroup2 = testDurableWorkflow.NewDurableTask("wait_for_or_group_2", func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
		start := time.Now()
		waitResult, err := ctx.WaitFor(
			hatchet.OrCondition(
				hatchet.SleepCondition(time.Duration(6*sleepTime)*time.Second),
				hatchet.UserEventCondition(eventKey, ""),
			),
		)
		if err != nil {
			return nil, err
		}

		key, eventID := extractWaitResult(waitResult)
		return map[string]any{
			"runtime":  time.Since(start).Seconds(),
			"key":      key,
			"event_id": eventID,
		}, nil
	})

	// --- Standalone durable tasks ---

	testWaitForSleepTwice = client.NewStandaloneDurableTask("wait-for-sleep-twice", func(ctx hatchet.DurableContext, input EmptyInput) (map[string]float64, error) {
		start := time.Now()
		if _, err := ctx.SleepFor(time.Duration(sleepTime) * time.Second); err != nil {
			recordInterruptCause(ctx)
			return map[string]float64{"runtime": -1.0}, nil
		}
		return map[string]float64{"runtime": time.Since(start).Seconds()}, nil
	})

	testEventLookback = client.NewStandaloneDurableTask("durable-event-lookback",
		func(ctx hatchet.DurableContext, input EventLookbackInput) (map[string]any, error) {
			start := time.Now()
			now, err := ctx.Now()
			if err != nil {
				return nil, err
			}

			event, err := ctx.WaitForEvent(lookbackEventKey, "",
				hatchet.WithEventScope(input.Scope),
				hatchet.WithConsiderEventsSince(now.Add(-lookbackWindow)),
			)
			if err != nil {
				return nil, err
			}

			var evt LookbackEvent
			if err := event.Unmarshal(&evt); err != nil {
				return nil, err
			}

			return map[string]any{
				"elapsed": time.Since(start).Seconds(),
				"order":   evt.Order,
			}, nil
		})

	testOrEventLookback = client.NewStandaloneDurableTask("durable-or-event-lookback",
		func(ctx hatchet.DurableContext, input EventLookbackInput) (map[string]any, error) {
			start := time.Now()
			now, err := ctx.Now()
			if err != nil {
				return nil, err
			}

			_, err = ctx.WaitFor(
				hatchet.OrCondition(
					hatchet.SleepCondition(time.Duration(sleepTime)*time.Second),
					hatchet.UserEventCondition(lookbackEventKey, "",
						hatchet.WithEventScope(input.Scope),
						hatchet.WithConsiderEventsSince(now.Add(-lookbackWindow)),
					),
				),
			)
			if err != nil {
				return nil, err
			}

			return map[string]any{"elapsed": time.Since(start).Seconds()}, nil
		})

	testTwoEventsLookback = client.NewStandaloneDurableTask("durable-two-events-lookback",
		func(ctx hatchet.DurableContext, input EventLookbackInput) (map[string]any, error) {
			start := time.Now()
			now, err := ctx.Now()
			if err != nil {
				return nil, err
			}

			event1, err := ctx.WaitForEvent(lookbackKey1, "",
				hatchet.WithEventScope(input.Scope),
				hatchet.WithConsiderEventsSince(now.Add(-lookbackWindow)),
			)
			if err != nil {
				return nil, err
			}

			event2, err := ctx.WaitForEvent(lookbackKey2, "",
				hatchet.WithEventScope(input.Scope),
				hatchet.WithConsiderEventsSince(now.Add(-lookbackWindow)),
			)
			if err != nil {
				return nil, err
			}

			var evt1, evt2 LookbackEvent
			if err := event1.Unmarshal(&evt1); err != nil {
				return nil, err
			}
			if err := event2.Unmarshal(&evt2); err != nil {
				return nil, err
			}

			return map[string]any{
				"elapsed": time.Since(start).Seconds(),
				"order1":  evt1.Order,
				"order2":  evt2.Order,
			}, nil
		})

	testSpawnChildTask = client.NewStandaloneTask("spawn-child-task", func(ctx hatchet.Context, input DurableBulkSpawnInput) (map[string]string, error) {
		return map[string]string{"message": fmt.Sprintf("hello from child %d", input.N)}, nil
	})

	testDurableWithSpawn = client.NewStandaloneDurableTask("durable-with-spawn",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			childResult, err := testSpawnChildTask.Run(ctx, DurableBulkSpawnInput{N: 1})
			if err != nil {
				return nil, err
			}
			var childMap map[string]any
			if err := childResult.Into(&childMap); err != nil {
				return nil, err
			}
			return map[string]any{"child_output": childMap}, nil
		},
		hatchet.WithExecutionTimeout(10*time.Second),
	)

	testDurableWithBulkSpawn = client.NewStandaloneDurableTask("durable-with-bulk-spawn",
		func(ctx hatchet.DurableContext, input DurableBulkSpawnInput) (map[string]any, error) {
			inputs := make([]hatchet.RunManyOpt, input.N)
			for i := 0; i < input.N; i++ {
				inputs[i] = hatchet.RunManyOpt{Input: DurableBulkSpawnInput{N: i}}
			}
			refs, err := testSpawnChildTask.RunMany(ctx, inputs)
			if err != nil {
				return nil, err
			}
			outputs := make([]map[string]string, len(refs))
			for i, ref := range refs {
				result, err := ref.Result()
				if err != nil {
					return nil, err
				}
				var m map[string]string
				if err := result.TaskOutput("spawn-child-task").Into(&m); err != nil {
					return nil, err
				}
				outputs[i] = m
			}
			return map[string]any{"child_outputs": outputs}, nil
		},
	)

	testDurableWithLoopSpawn = client.NewStandaloneDurableTask("durable-with-loop-spawn",
		func(ctx hatchet.DurableContext, input DurableBulkSpawnInput) (map[string]any, error) {
			refs := make([]*hatchet.WorkflowRunRef, input.N)
			for i := 0; i < input.N; i++ {
				ref, err := testSpawnChildTask.RunNoWait(ctx, DurableBulkSpawnInput{N: i})
				if err != nil {
					return nil, err
				}
				refs[i] = ref
			}

			outputs := make([]map[string]string, len(refs))
			for i, ref := range refs {
				result, err := ref.Result()
				if err != nil {
					return nil, err
				}
				var m map[string]string
				if err := result.TaskOutput("spawn-child-task").Into(&m); err != nil {
					return nil, err
				}
				outputs[i] = m
			}
			return map[string]any{"child_outputs": outputs}, nil
		},
	)

	testDurableSleepEventSpawn = client.NewStandaloneDurableTask("durable-sleep-event-spawn",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			start := time.Now()
			if _, err := ctx.SleepFor(time.Duration(sleepTime) * time.Second); err != nil {
				return nil, err
			}
			if _, err := ctx.WaitForEvent(eventKey, "true"); err != nil {
				return nil, err
			}
			childResult, err := testSpawnChildTask.Run(ctx, DurableBulkSpawnInput{N: 1})
			if err != nil {
				return nil, err
			}
			var childMap map[string]any
			if err := childResult.Into(&childMap); err != nil {
				return nil, err
			}
			return map[string]any{
				"runtime":      time.Since(start).Seconds(),
				"child_output": childMap,
			}, nil
		},
	)

	testDurableNonDeterminism = client.NewStandaloneDurableTask("durable-non-determinism",
		func(ctx hatchet.DurableContext, input EmptyInput) (NonDeterminismOutput, error) {
			sleepTimeSec := int(ctx.InvocationCount()) * 2

			err := func() error {
				_, err := ctx.SleepFor(time.Duration(sleepTimeSec) * time.Second)
				return err
			}()

			if err != nil {
				if nde, ok := hatchet.IsNonDeterminismError(err); ok {
					return NonDeterminismOutput{
						AttemptNumber:          int(ctx.InvocationCount()),
						SleepTime:              sleepTimeSec,
						NonDeterminismDetected: true,
						NodeID:                 intPtr(int(nde.NodeID)),
					}, nil
				}
				return NonDeterminismOutput{}, err
			}

			return NonDeterminismOutput{
				AttemptNumber: int(ctx.InvocationCount()),
				SleepTime:     sleepTimeSec,
			}, nil
		},
		hatchet.WithExecutionTimeout(10*time.Second),
	)

	testDurableReplayReset = client.NewStandaloneDurableTask("durable-replay-reset",
		func(ctx hatchet.DurableContext, input EmptyInput) (ReplayResetResponse, error) {
			start := time.Now()
			if _, err := ctx.SleepFor(time.Duration(replayResetSleepTime) * time.Second); err != nil {
				return ReplayResetResponse{}, err
			}
			sleep1 := time.Since(start).Seconds()

			start = time.Now()
			if _, err := ctx.SleepFor(time.Duration(replayResetSleepTime) * time.Second); err != nil {
				return ReplayResetResponse{}, err
			}
			sleep2 := time.Since(start).Seconds()

			start = time.Now()
			if _, err := ctx.SleepFor(time.Duration(replayResetSleepTime) * time.Second); err != nil {
				return ReplayResetResponse{}, err
			}
			sleep3 := time.Since(start).Seconds()

			return ReplayResetResponse{
				Sleep1Duration: sleep1,
				Sleep2Duration: sleep2,
				Sleep3Duration: sleep3,
			}, nil
		},
		hatchet.WithExecutionTimeout(20*time.Second),
	)

	testMemoTask = client.NewStandaloneDurableTask("memo-task",
		func(ctx hatchet.DurableContext, input MemoInput) (SleepResult, error) {
			start := time.Now()

			raw, err := ctx.Memo("expensive-computation", func() (any, error) {
				time.Sleep(time.Duration(sleepTime) * time.Second)
				return SleepResult{Message: input.Message, Duration: float64(sleepTime)}, nil
			})
			if err != nil {
				return SleepResult{}, err
			}

			var sr SleepResult
			if err := json.Unmarshal(raw, &sr); err != nil {
				return SleepResult{}, err
			}

			return SleepResult{Message: sr.Message, Duration: time.Since(start).Seconds()}, nil
		},
	)

	testMemoNowCaching = client.NewStandaloneDurableTask("memo-now-caching",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]string, error) {
			now, err := ctx.Now()
			if err != nil {
				return nil, err
			}
			return map[string]string{"start_time": now.Format(time.RFC3339Nano)}, nil
		},
	)

	testDurableSpawnDAG = client.NewStandaloneDurableTask("durable-spawn-dag",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			sleepStart := time.Now()
			sleepResult, err := ctx.SleepFor(1 * time.Second)
			if err != nil {
				return nil, err
			}
			sleepDuration := time.Since(sleepStart).Seconds()

			spawnStart := time.Now()
			spawnResult, err := testDagChildWorkflow.Run(ctx, EmptyInput{})
			if err != nil {
				return nil, err
			}
			spawnDuration := time.Since(spawnStart).Seconds()

			return map[string]any{
				"sleep_duration": sleepDuration,
				"sleep_result":   sleepResult,
				"spawn_duration": spawnDuration,
				"spawn_result":   spawnResult.Raw(),
			}, nil
		},
		hatchet.WithExecutionTimeout(10*time.Second),
	)

	// --- Error propagation test workflows ---

	testErrorRaisingTask = client.NewStandaloneTask("error-raising-task",
		func(ctx hatchet.Context, input ErrorRaisingInput) (map[string]any, error) {
			return nil, fmt.Errorf("%s", input.ErrorMessage)
		},
	)

	testErrorRaisingDurableParent = client.NewStandaloneDurableTask("error-raising-durable-parent",
		func(ctx hatchet.DurableContext, input ErrorRaisingInput) (map[string]any, error) {
			ref, err := testErrorRaisingTask.RunNoWait(ctx, input)
			if err != nil {
				return nil, err
			}

			_, childErr := ref.Result()
			childRaised := childErr != nil
			childErrorStr := ""
			if childErr != nil {
				childErrorStr = childErr.Error()
			}

			return map[string]any{
				"child_raised":           childRaised,
				"child_error_str":        childErrorStr,
				"child_run_external_id":  ref.RunId,
				"parent_run_external_id": ctx.WorkflowRunId(),
			}, nil
		},
		hatchet.WithExecutionTimeout(30*time.Second),
	)

	// --- Eviction test workflows ---

	testEvictionChildTask = client.NewStandaloneTask("eviction-child-task",
		func(ctx hatchet.Context, input EmptyInput) (map[string]any, error) {
			time.Sleep(time.Duration(longSleepSeconds) * time.Second)
			return map[string]any{"child_status": "completed"}, nil
		},
	)

	type BulkChildInput struct {
		SleepFor int `json:"sleep_for"`
	}

	testEvictionBulkChildTask = client.NewStandaloneTask("eviction-bulk-child-task",
		func(ctx hatchet.Context, input BulkChildInput) (map[string]any, error) {
			time.Sleep(time.Duration(input.SleepFor) * time.Second)
			return map[string]any{"sleep_for": input.SleepFor, "status": "completed"}, nil
		},
	)

	testEvictableSleep = client.NewStandaloneDurableTask("evictable-sleep",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			if _, err := ctx.SleepFor(time.Duration(longSleepSeconds) * time.Second); err != nil {
				recordInterruptCause(ctx)
				return nil, err
			}
			return map[string]any{"status": "completed"}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
		hatchet.WithEvictionPolicy(evictionPolicy),
	)

	testEvictableWaitForEvent = client.NewStandaloneDurableTask("evictable-wait-for-event",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			if _, err := ctx.WaitForEvent(evictionEventKey, "true"); err != nil {
				return nil, err
			}
			return map[string]any{"status": "completed"}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
		hatchet.WithEvictionPolicy(evictionPolicy),
	)

	testEvictableChildSpawn = client.NewStandaloneDurableTask("evictable-child-spawn",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			childResult, err := testEvictionChildTask.Run(ctx, EmptyInput{})
			if err != nil {
				return nil, err
			}
			var childMap map[string]any
			if err := childResult.Into(&childMap); err != nil {
				return nil, err
			}
			return map[string]any{"child": childMap, "status": "completed"}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
		hatchet.WithEvictionPolicy(evictionPolicy),
	)

	testEvictableChildBulkSpawn = client.NewStandaloneDurableTask("evictable-child-bulk-spawn",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			inputs := make([]hatchet.RunManyOpt, 3)
			for i := 0; i < 3; i++ {
				inputs[i] = hatchet.RunManyOpt{
					Input: BulkChildInput{SleepFor: (evictionTTLSeconds + 5) * (i + 1)},
				}
			}
			refs, err := testEvictionBulkChildTask.RunMany(ctx, inputs)
			if err != nil {
				return nil, err
			}
			results := make([]map[string]any, len(refs))
			for i, ref := range refs {
				result, err := ref.Result()
				if err != nil {
					return nil, err
				}
				var m map[string]any
				if err := result.TaskOutput("eviction-bulk-child-task").Into(&m); err != nil {
					return nil, err
				}
				results[i] = m
			}
			return map[string]any{"child_results": results}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
		hatchet.WithEvictionPolicy(evictionPolicy),
	)

	testMultipleEviction = client.NewStandaloneDurableTask("multiple-eviction",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			if _, err := ctx.SleepFor(time.Duration(longSleepSeconds) * time.Second); err != nil {
				return nil, err
			}
			if _, err := ctx.SleepFor(time.Duration(longSleepSeconds) * time.Second); err != nil {
				return nil, err
			}
			return map[string]any{"status": "completed"}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
		hatchet.WithEvictionPolicy(evictionPolicy),
	)

	testCapacityEvictableSleep = client.NewStandaloneDurableTask("capacity-evictable-sleep",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			if _, err := ctx.SleepFor(20 * time.Second); err != nil {
				return nil, err
			}
			return map[string]any{"status": "completed"}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
		hatchet.WithEvictionPolicy(capacityEvictionPolicy),
	)

	testNonEvictableSleep = client.NewStandaloneDurableTask("non-evictable-sleep",
		func(ctx hatchet.DurableContext, input EmptyInput) (map[string]any, error) {
			if _, err := ctx.SleepFor(10 * time.Second); err != nil {
				return nil, err
			}
			return map[string]any{"status": "completed"}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
		hatchet.WithEvictionPolicy(nonEvictablePolicy),
	)

	testDurableTriggerCtxAfterCancel = client.NewStandaloneDurableTask("durable-trigger-ctx-after-cancel",
		func(ctx hatchet.DurableContext, input triggerContextE2EInput) (map[string]any, error) {
			if input.Mode == "canceled_trigger_ctx" {
				canceledAck, cancelAck := context.WithCancel(context.Background())
				cancelAck()
				_, spawnErr := testSpawnChildTask.RunNoWait(
					ctx,
					DurableBulkSpawnInput{N: 1},
					hatchet.WithTriggerContext(canceledAck),
				)
				triggerContextE2EResults.Store(ctx.StepRunId(), triggerContextE2EResult{
					spawnErr:  spawnErr,
					parentErr: ctx.GetContext().Err(),
				})
				return map[string]any{"status": "completed"}, nil
			}

			if _, err := ctx.SleepFor(30 * time.Second); err != nil {
				if errors.Is(context.Cause(ctx), hatchet.ErrTaskCancelled) {
					var res triggerContextE2EResult
					switch input.Mode {
					case "default":
						_, res.spawnErr = testSpawnChildTask.RunNoWait(ctx, DurableBulkSpawnInput{N: 1})
					case "detached":
						ackCtx, cancelAck := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), 10*time.Second)
						defer cancelAck()

						ref, spawnErr := testSpawnChildTask.RunNoWait(
							ctx,
							DurableBulkSpawnInput{N: 1},
							hatchet.WithTriggerContext(ackCtx),
						)
						res.spawnErr = spawnErr
						if ref != nil {
							res.runIDs = []string{ref.RunId}
							_, res.resultErr = ref.Result()
						}
					case "run_many":
						ackCtx, cancelAck := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), 10*time.Second)
						defer cancelAck()
						ignoredCtx, cancelIgnored := context.WithCancel(context.Background())
						cancelIgnored()

						refs, spawnErr := testSpawnChildTask.RunMany(ctx, []hatchet.RunManyOpt{
							{Input: DurableBulkSpawnInput{N: 1}, Opts: []hatchet.RunOptFunc{hatchet.WithTriggerContext(ackCtx)}},
							{Input: DurableBulkSpawnInput{N: 2}, Opts: []hatchet.RunOptFunc{hatchet.WithTriggerContext(ignoredCtx)}},
						})
						res.spawnErr = spawnErr
						for _, ref := range refs {
							res.runIDs = append(res.runIDs, ref.RunId)
						}
						if len(refs) > 0 {
							_, res.resultErr = refs[0].Result()
						}
					}
					triggerContextE2EResults.Store(ctx.StepRunId(), res)
				}
				return nil, err
			}
			return map[string]any{"status": "completed"}, nil
		},
		hatchet.WithExecutionTimeout(5*time.Minute),
	)

	// --- DAG payload propagation test workflow ---
	// Reproduces the bug where downstream tasks don't receive the workflow input or
	// parent outputs. Both steps fail immediately if their payload is null/empty,
	// so any test that runs this workflow will fail if the bug is present.
	testDAGPayloadWorkflow = client.NewWorkflow("dag-payload-test-workflow")

	type DAGPayloadInput struct {
		WorkflowKey string `json:"workflow_key"`
		Iteration   int    `json:"iteration"`
	}

	type StepAOutput struct {
		Message string `json:"message"`
	}

	testDAGPayloadStepA = testDAGPayloadWorkflow.NewTask("dag-payload-step-a",
		func(ctx hatchet.Context, input DAGPayloadInput) (StepAOutput, error) {
			return StepAOutput{Message: "hello-from-step-a"}, nil
		},
		hatchet.WithRetries(2),
		hatchet.WithRetryBackoff(30, 130),
	)

	testDAGPayloadWorkflow.NewTask("dag-payload-step-b",
		func(ctx hatchet.Context, input DAGPayloadInput) (map[string]any, error) {
			// Fail on first attempt to reproduce the customer failure mode.
			// The retry is where the bug manifests: if the payload isn't propagated
			// to the retry, the checks below will catch it.
			if ctx.RetryCount() == 0 {
				return nil, fmt.Errorf("deliberate first-attempt failure")
			}
			if input.WorkflowKey == "" {
				return nil, fmt.Errorf("step B received empty workflow input on retry")
			}
			var parentOut StepAOutput
			if err := ctx.ParentOutput(testDAGPayloadStepA, &parentOut); err != nil {
				return nil, fmt.Errorf("step B could not read step A parent output on retry: %w", err)
			}
			if parentOut.Message == "" {
				return nil, fmt.Errorf("step B received empty parent output from step A on retry")
			}
			return map[string]any{"ok": true}, nil
		},
		hatchet.WithParents(testDAGPayloadStepA),
		hatchet.WithRetries(2),
		hatchet.WithRetryBackoff(4, 130),
		// needed to replicate the match condition bug
		hatchet.WithWaitFor(hatchet.SleepCondition(1*time.Second)),
		hatchet.WithExecutionTimeout(2*time.Minute),
	)

	// --- Batch task test workflows ---
	registerBatchAssignWorkflows(client)
}

func startTestWorker(client *hatchet.Client) (*hatchet.Worker, func() error, error) {
	registerAllWorkflows(client)
	registerSharedConcurrencyWorkflows(client)
	registerDynamicMaxRunsWorkflows(client)
	registerDynamicDagTasks(client)

	worker, err := client.NewWorker("e2e-durable-worker",
		hatchet.WithWorkflows(
			testDurableWorkflow,
			testDagChildWorkflow,
			testDAGPayloadWorkflow,
			testWaitForSleepTwice,
			testEventLookback,
			testOrEventLookback,
			testTwoEventsLookback,
			testSpawnChildTask,
			testDurableWithSpawn,
			testDurableWithBulkSpawn,
			testDurableWithLoopSpawn,
			testDurableSleepEventSpawn,
			testDurableNonDeterminism,
			testDurableReplayReset,
			testMemoTask,
			testMemoNowCaching,
			testDurableSpawnDAG,
			testEvictableSleep,
			testEvictableWaitForEvent,
			testEvictableChildSpawn,
			testEvictableChildBulkSpawn,
			testMultipleEviction,
			testCapacityEvictableSleep,
			testNonEvictableSleep,
			testEvictionChildTask,
			testEvictionBulkChildTask,
			testDurableTriggerCtxAfterCancel,
			testErrorRaisingTask,
			testErrorRaisingDurableParent,
			testBatchSimple,
			testBatchKeyed,
			testBatchKeyedFailable,
			testBatchKeyedInterval,
			testBatchLarge,
			testBatchSingle,
			testBatchOrdered,
			testBatchBroadcast,
			testBatchChild,
			testBatchChildBatch,
			testBatchChildSpawn,
			testBatchChildBatchSpawn,
			testSharedConcA,
			testSharedConcB,
			testSharedConcMixed,
			testDynamicMaxRuns,
			testDynamicDagGreet,
			testDynamicDagShout,
			testDynamicDagSkipped,
		),
		hatchet.WithDurableSlots(10),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create worker: %w", err)
	}

	cleanup, err := worker.Start()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to start worker: %w", err)
	}

	// Give the worker a moment to register with the server
	time.Sleep(5 * time.Second)

	return worker, cleanup, nil
}

// extractWaitResult extracts the first key and first sub-key from a WaitResult.
func extractWaitResult(result *worker.WaitResult) (string, string) {
	if result == nil {
		return "", ""
	}
	keys := result.Keys()
	if len(keys) == 0 {
		return "", ""
	}
	key := keys[0]
	return key, key
}

func intPtr(v int) *int {
	return &v
}
