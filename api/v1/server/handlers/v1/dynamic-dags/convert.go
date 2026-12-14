package dynamicdags

import (
	"encoding/json"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/enums"
)

func toCreateTaskOpts(task *gen.V1DynamicDagTask) (*contracts.CreateTaskOpts, error) {
	opts := &contracts.CreateTaskOpts{
		ReadableId: task.ReadableId,
		Action:     task.Action,
	}

	if task.Parents != nil {
		opts.Parents = *task.Parents
	}

	if task.Conditions == nil {
		return opts, nil
	}

	conditions := &contracts.TaskConditions{}

	if task.Conditions.ParentOverrideConditions != nil {
		for _, c := range *task.Conditions.ParentOverrideConditions {
			base, err := toBaseMatchCondition(c.ReadableDataKey, c.Action, c.OrGroupId, c.Expression)

			if err != nil {
				return nil, err
			}

			conditions.ParentOverrideConditions = append(conditions.ParentOverrideConditions, &contracts.ParentOverrideMatchCondition{
				Base:             base,
				ParentReadableId: c.ParentReadableId,
			})
		}
	}

	if task.Conditions.SleepConditions != nil {
		for _, c := range *task.Conditions.SleepConditions {
			base, err := toBaseMatchCondition(c.ReadableDataKey, c.Action, c.OrGroupId, nil)

			if err != nil {
				return nil, err
			}

			conditions.SleepConditions = append(conditions.SleepConditions, &contracts.SleepMatchCondition{
				Base:     base,
				SleepFor: c.SleepFor,
			})
		}
	}

	if task.Conditions.UserEventConditions != nil {
		for _, c := range *task.Conditions.UserEventConditions {
			base, err := toBaseMatchCondition(c.ReadableDataKey, c.Action, c.OrGroupId, c.Expression)

			if err != nil {
				return nil, err
			}

			conditions.UserEventConditions = append(conditions.UserEventConditions, &contracts.UserEventMatchCondition{
				Base:         base,
				UserEventKey: c.UserEventKey,
			})
		}
	}

	opts.Conditions = conditions

	return opts, nil
}

func toBaseMatchCondition(readableDataKey string, action gen.V1DynamicDagConditionAction, orGroupId uuid.UUID, expression *string) (*contracts.BaseMatchCondition, error) {
	protoAction, err := enums.ToProto[contracts.Action](enums.V1MatchConditionAction(action))

	if err != nil {
		return nil, err
	}

	base := &contracts.BaseMatchCondition{
		ReadableDataKey: readableDataKey,
		Action:          protoAction,
		OrGroupId:       orGroupId.String(),
	}

	if expression != nil {
		base.Expression = *expression
	}

	return base, nil
}

func toV1DynamicDag(dag *contracts.DynamicDag) (*gen.V1DynamicDag, error) {
	workflowId, err := uuid.Parse(dag.WorkflowId)

	if err != nil {
		return nil, err
	}

	workflowVersionId, err := uuid.Parse(dag.WorkflowVersionId)

	if err != nil {
		return nil, err
	}

	res := &gen.V1DynamicDag{
		WorkflowId:        workflowId,
		WorkflowVersionId: workflowVersionId,
		Name:              dag.Dag.Name,
		Tasks:             make([]gen.V1DynamicDagTask, len(dag.Dag.Tasks)),
	}

	for i, task := range dag.Dag.Tasks {
		t, err := toV1DynamicDagTask(task)

		if err != nil {
			return nil, err
		}

		res.Tasks[i] = *t
	}

	if dag.Dag.OnFailureTask != nil {
		res.OnFailureTask, err = toV1DynamicDagTask(dag.Dag.OnFailureTask)

		if err != nil {
			return nil, err
		}
	}

	if len(dag.Dag.InputJsonSchema) > 0 {
		var schema map[string]interface{}

		if err := json.Unmarshal(dag.Dag.InputJsonSchema, &schema); err != nil {
			return nil, err
		}

		res.InputJsonSchema = &schema
	}

	return res, nil
}

func toV1DynamicDagTask(task *contracts.CreateTaskOpts) (*gen.V1DynamicDagTask, error) {
	res := &gen.V1DynamicDagTask{
		ReadableId: task.ReadableId,
		Action:     task.Action,
		Parents:    &task.Parents,
	}

	if task.Conditions == nil {
		return res, nil
	}

	parentOverrideConditions := make([]gen.V1DynamicDagParentOverrideCondition, len(task.Conditions.ParentOverrideConditions))

	for i, c := range task.Conditions.ParentOverrideConditions {
		action, orGroupId, err := fromBaseMatchCondition(c.Base)

		if err != nil {
			return nil, err
		}

		parentOverrideConditions[i] = gen.V1DynamicDagParentOverrideCondition{
			ReadableDataKey:  c.Base.ReadableDataKey,
			Action:           action,
			OrGroupId:        orGroupId,
			Expression:       &c.Base.Expression,
			ParentReadableId: c.ParentReadableId,
		}
	}

	sleepConditions := make([]gen.V1DynamicDagSleepCondition, len(task.Conditions.SleepConditions))

	for i, c := range task.Conditions.SleepConditions {
		action, orGroupId, err := fromBaseMatchCondition(c.Base)

		if err != nil {
			return nil, err
		}

		sleepConditions[i] = gen.V1DynamicDagSleepCondition{
			ReadableDataKey: c.Base.ReadableDataKey,
			Action:          action,
			OrGroupId:       orGroupId,
			SleepFor:        c.SleepFor,
		}
	}

	userEventConditions := make([]gen.V1DynamicDagUserEventCondition, len(task.Conditions.UserEventConditions))

	for i, c := range task.Conditions.UserEventConditions {
		action, orGroupId, err := fromBaseMatchCondition(c.Base)

		if err != nil {
			return nil, err
		}

		userEventConditions[i] = gen.V1DynamicDagUserEventCondition{
			ReadableDataKey: c.Base.ReadableDataKey,
			Action:          action,
			OrGroupId:       orGroupId,
			Expression:      &c.Base.Expression,
			UserEventKey:    c.UserEventKey,
		}
	}

	res.Conditions = &gen.V1DynamicDagTaskConditions{
		ParentOverrideConditions: &parentOverrideConditions,
		SleepConditions:          &sleepConditions,
		UserEventConditions:      &userEventConditions,
	}

	return res, nil
}

func fromBaseMatchCondition(base *contracts.BaseMatchCondition) (gen.V1DynamicDagConditionAction, uuid.UUID, error) {
	action, err := enums.FromProto[enums.V1MatchConditionAction](base.Action)

	if err != nil {
		return "", uuid.Nil, err
	}

	orGroupId, err := uuid.Parse(base.OrGroupId)

	if err != nil {
		return "", uuid.Nil, err
	}

	return gen.V1DynamicDagConditionAction(action), orGroupId, nil
}
