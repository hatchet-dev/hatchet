package hatchet

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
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
// Create it once with Create, then either save GetWorkflowId and fetch it later with
// DynamicDagsClient.Get, or save ToJSON and rebuild it later without calling Hatchet with
// DynamicDagsClient.FromJSON. Either way it runs like any other workflow. Every run's input is
// passed to each task, so every task must accept the same input type.
type DynamicDag struct {
	client          *Client
	workflowId      string
	workflow        *Workflow
	request         *v1.CreateWorkflowVersionRequest
	standaloneTasks []*StandaloneTask
}

// NewDynamicDag defines a DAG of standalone tasks that workers have already registered. Call Create
// on the result to register it with Hatchet. Returns an error if tasks is empty, a task appears
// more than once, or a task's parent is not in tasks.
func (c *Client) NewDynamicDag(name string, tasks []DynamicDagTask) (*DynamicDag, error) {
	workflowName := newWorkflow(name, c.legacyClient, c.payloadEncryptor).GetName()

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

	for _, opts := range taskOpts {
		for _, parent := range opts.Parents {
			if !taskNames[parent] {
				return nil, fmt.Errorf("task %s has parent %s, which is not in the dynamic dag", opts.ReadableId, parent)
			}
		}
	}

	request := &v1.CreateWorkflowVersionRequest{
		Name:  workflowName,
		Tasks: taskOpts,
	}

	return newDynamicDag("", request, standaloneTasks, c)
}

// DynamicDagsClient fetches dynamic DAGs created with Client.NewDynamicDag, or rebuilds them from
// saved JSON.
type DynamicDagsClient struct {
	client *Client
}

// DynamicDags returns a client for fetching dynamic DAGs or rebuilding them from saved JSON.
func (c *Client) DynamicDags() *DynamicDagsClient {
	return &DynamicDagsClient{client: c}
}

// Get fetches the dynamic DAG with the given workflow id, as returned by GetWorkflowId after Create,
// to run it. tasks are the standalone tasks the DAG runs; returns an error if the DAG runs a task that
// is not in tasks.
func (c *DynamicDagsClient) Get(ctx context.Context, workflowId string, tasks []*StandaloneTask) (*DynamicDag, error) {
	if err := c.client.checkEngineSupportsDynamicDags(ctx); err != nil {
		return nil, err
	}

	response, err := c.client.legacyClient.Admin().GetDynamicDag(ctx, workflowId)
	if err != nil {
		return nil, err
	}

	return newDynamicDagFromProto(response, tasks, c.client)
}

// FromJSON rebuilds a created DynamicDag from the output of its ToJSON, without calling Hatchet, to
// run it. tasks are the standalone tasks the DAG runs; returns an error if the DAG runs a task that is
// not in tasks.
func (c *DynamicDagsClient) FromJSON(dagJSON []byte, tasks []*StandaloneTask) (*DynamicDag, error) {
	dag := &v1.DynamicDag{}

	if err := protojson.Unmarshal(dagJSON, dag); err != nil {
		return nil, fmt.Errorf("could not parse dynamic dag json: %w", err)
	}

	return newDynamicDagFromProto(dag, tasks, c.client)
}

func newDynamicDagFromProto(dag *v1.DynamicDag, tasks []*StandaloneTask, client *Client) (*DynamicDag, error) {
	actionToStandaloneTask := make(map[string]*StandaloneTask, len(tasks))
	for _, standaloneTask := range tasks {
		standaloneRequest, _, _, _ := standaloneTask.Dump()
		actionToStandaloneTask[standaloneRequest.Tasks[0].Action] = standaloneTask
	}

	dagTasks := make([]*StandaloneTask, len(dag.Dag.Tasks))

	for i, taskOpts := range dag.Dag.Tasks {
		standaloneTask, ok := actionToStandaloneTask[taskOpts.Action]
		if !ok {
			return nil, fmt.Errorf("the dynamic dag runs task %q (action %q), which is not in tasks", taskOpts.ReadableId, taskOpts.Action)
		}

		dagTasks[i] = standaloneTask
	}

	return newDynamicDag(dag.WorkflowId, dag.Dag, dagTasks, client)
}

func newDynamicDag(workflowId string, request *v1.CreateWorkflowVersionRequest, standaloneTasks []*StandaloneTask, client *Client) (*DynamicDag, error) {
	if len(standaloneTasks) == 0 {
		return nil, errors.New("a dynamic dag must have at least one task")
	}

	return &DynamicDag{
		client:          client,
		workflowId:      workflowId,
		workflow:        newWorkflow(request.Name, client.legacyClient, client.payloadEncryptor),
		request:         request,
		standaloneTasks: standaloneTasks,
	}, nil
}

// Create registers this DAG with Hatchet so it can be run. Every task must already be registered by
// a worker. Replaces the DAG if a dynamic DAG with this name already exists, and returns an error if the name belongs to any other workflow. Returns the DAG as
// Hatchet stored it, whose GetWorkflowId or ToJSON can be saved to rebuild it later.
func (d *DynamicDag) Create(ctx context.Context) (*DynamicDag, error) {
	if err := d.client.checkEngineSupportsDynamicDags(ctx); err != nil {
		return nil, err
	}

	response, err := d.client.legacyClient.Admin().CreateDynamicDag(ctx, d.request)
	if err != nil {
		return nil, err
	}

	return newDynamicDag(response.WorkflowId, d.request, d.standaloneTasks, d.client)
}

// GetWorkflowId returns the DAG's workflow id, which is empty until the DAG has been created.
func (d *DynamicDag) GetWorkflowId() string {
	return d.workflowId
}

// ToJSON serializes this created DAG so it can be saved and rebuilt later with
// DynamicDagsClient.FromJSON. Returns an error if the DAG has not been created.
func (d *DynamicDag) ToJSON() ([]byte, error) {
	if d.workflowId == "" {
		return nil, errors.New("only a created dynamic dag can be serialized")
	}

	return protojson.Marshal(&v1.DynamicDag{Dag: d.request, WorkflowId: d.workflowId})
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
