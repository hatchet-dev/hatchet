package hatchet

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	v0Client "github.com/hatchet-dev/hatchet/pkg/client"
	"github.com/hatchet-dev/hatchet/sdks/go/internal"
	"github.com/hatchet-dev/hatchet/sdks/go/internal/task"
)

// DynamicDagTask is a standalone task in a dynamic DAG, with the standalone tasks it runs after and
// its conditions.
type DynamicDagTask struct {
	// Task is the standalone task to run.
	Task *StandaloneTask

	// Parents are the standalone tasks in the same DAG that must finish before Task runs.
	Parents []*StandaloneTask

	// WaitFor is a condition that must be met before Task runs.
	WaitFor Condition

	// SkipIf is a condition that skips Task.
	SkipIf Condition

	// CancelIf is a condition that cancels Task.
	CancelIf Condition
}

// DynamicDag is a DAG of standalone tasks that workers have already registered, built at runtime.
// Create it once with Create, save ToJSON, and rebuild it later with Client.NewDynamicDagFromJSON to
// run it like any other workflow. Every run's input is passed to each task, so every task must
// accept the same input type.
type DynamicDag struct {
	workflow        *Workflow
	request         *v1.CreateWorkflowVersionRequest
	standaloneTasks []*StandaloneTask
}

// NewDynamicDag defines a DAG of standalone tasks that workers have already registered. Call Create
// on the result to register it with Hatchet. Returns an error if tasks is empty or a task appears
// more than once.
func (c *Client) NewDynamicDag(name string, tasks []DynamicDagTask) (*DynamicDag, error) {
	workflowName := newWorkflow(name, c.legacyClient).GetName()

	taskOpts := make([]*v1.CreateTaskOpts, len(tasks))
	standaloneTasks := make([]*StandaloneTask, len(tasks))
	taskNames := make(map[string]bool, len(tasks))

	for i, dagTask := range tasks {
		standaloneRequest, _, _, _ := dagTask.Task.Dump()
		standaloneTaskOpts := standaloneRequest.Tasks[0]

		if taskNames[standaloneTaskOpts.ReadableId] {
			return nil, fmt.Errorf("task %s appears more than once in the dynamic dag", standaloneTaskOpts.ReadableId)
		}

		taskNames[standaloneTaskOpts.ReadableId] = true

		parents := make([]string, len(dagTask.Parents))
		for j, parent := range dagTask.Parents {
			parents[j] = parent.GetTaskName()
		}

		taskOpts[i] = &v1.CreateTaskOpts{
			ReadableId: standaloneTaskOpts.ReadableId,
			Action:     standaloneTaskOpts.Action,
			Parents:    parents,
			Conditions: task.BuildTaskConditionsProto(dagTask.WaitFor, dagTask.SkipIf, dagTask.CancelIf),
		}
		standaloneTasks[i] = dagTask.Task
	}

	request := &v1.CreateWorkflowVersionRequest{
		Name:  workflowName,
		Tasks: taskOpts,
	}

	return newDynamicDag(request, standaloneTasks, c.legacyClient)
}

// NewDynamicDagFromJSON rebuilds a DynamicDag from the output of its ToJSON, to run it. This does not
// call Hatchet, so the DAG must have been created already. tasks are the standalone tasks the DAG
// runs; returns an error if the DAG runs a task that is not in tasks.
func (c *Client) NewDynamicDagFromJSON(dagJSON []byte, tasks []*StandaloneTask) (*DynamicDag, error) {
	request := &v1.CreateWorkflowVersionRequest{}

	if err := protojson.Unmarshal(dagJSON, request); err != nil {
		return nil, fmt.Errorf("could not parse dynamic dag json: %w", err)
	}

	return newDynamicDagFromRequest(request, tasks, c.legacyClient)
}

func newDynamicDagFromRequest(request *v1.CreateWorkflowVersionRequest, tasks []*StandaloneTask, legacyClient v0Client.Client) (*DynamicDag, error) {
	actionToStandaloneTask := make(map[string]*StandaloneTask, len(tasks))
	for _, standaloneTask := range tasks {
		standaloneRequest, _, _, _ := standaloneTask.Dump()
		actionToStandaloneTask[standaloneRequest.Tasks[0].Action] = standaloneTask
	}

	dagTasks := make([]*StandaloneTask, len(request.Tasks))

	for i, taskOpts := range request.Tasks {
		standaloneTask, ok := actionToStandaloneTask[taskOpts.Action]
		if !ok {
			return nil, fmt.Errorf("the dynamic dag runs task %q (action %q), which is not in tasks", taskOpts.ReadableId, taskOpts.Action)
		}

		dagTasks[i] = standaloneTask
	}

	return newDynamicDag(request, dagTasks, legacyClient)
}

func newDynamicDag(request *v1.CreateWorkflowVersionRequest, standaloneTasks []*StandaloneTask, legacyClient v0Client.Client) (*DynamicDag, error) {
	if len(standaloneTasks) == 0 {
		return nil, errors.New("a dynamic dag must have at least one task")
	}

	return &DynamicDag{
		workflow:        newWorkflow(request.Name, legacyClient),
		request:         request,
		standaloneTasks: standaloneTasks,
	}, nil
}

// Create registers this DAG with Hatchet so it can be run, unless a dynamic DAG with its name already
// exists. Every task must already be registered by a worker. Returns the DAG Hatchet has stored under
// this name, which is this one unless it already existed.
func (d *DynamicDag) Create(ctx context.Context) (*DynamicDag, error) {
	response, err := d.workflow.v0Client.Admin().CreateDynamicDag(ctx, d.request)
	if err != nil {
		return nil, err
	}

	return newDynamicDagFromRequest(response.Dag, d.standaloneTasks, d.workflow.v0Client)
}

// ToJSON serializes this DAG so it can be saved and rebuilt later with Client.NewDynamicDagFromJSON.
func (d *DynamicDag) ToJSON() ([]byte, error) {
	return protojson.Marshal(d.request)
}

// GetTaskOutput returns one task's output from the result of a run of this DAG. Returns an error if
// the task is not in this DAG.
func (d *DynamicDag) GetTaskOutput(result *WorkflowResult, standaloneTask *StandaloneTask) (*TaskResult, error) {
	if !slices.Contains(d.standaloneTasks, standaloneTask) {
		return nil, fmt.Errorf("%s is not in this dynamic dag", standaloneTask.GetTaskName())
	}

	return result.TaskOutput(standaloneTask.GetTaskName()), nil
}

// GetName returns the DAG's name, including the namespace if the client has one.
func (d *DynamicDag) GetName() string {
	return d.workflow.GetName()
}

// Dump implements the WorkflowBase interface for internal use.
func (d *DynamicDag) Dump() (*v1.CreateWorkflowVersionRequest, []internal.NamedFunction, []internal.NamedFunction, internal.WrappedTaskFn) {
	return d.request, nil, nil, nil
}

// Run executes the DAG with the provided input and waits for completion.
func (d *DynamicDag) Run(ctx context.Context, input any, opts ...RunOptFunc) (*WorkflowResult, error) {
	return d.workflow.Run(ctx, input, opts...)
}

// RunNoWait executes the DAG with the provided input without waiting for completion.
func (d *DynamicDag) RunNoWait(ctx context.Context, input any, opts ...RunOptFunc) (*WorkflowRunRef, error) {
	return d.workflow.RunNoWait(ctx, input, opts...)
}

// RunMany executes multiple runs of the DAG with different inputs. The returned results are in the
// same order as the inputs.
func (d *DynamicDag) RunMany(ctx context.Context, inputs []RunManyOpt) ([]WorkflowRunRef, error) {
	return d.workflow.RunMany(ctx, inputs)
}
