package tasks

import (
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/internal/enumerables"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

func toTasksFilter(filter *gen.V1TaskFilter) *contracts.TasksFilter {
	result := &contracts.TasksFilter{
		Since: timestamppb.New(filter.Since),
	}

	if filter.Until != nil {
		result.Until = timestamppb.New(*filter.Until)
	}

	if filter.Statuses != nil {
		result.Statuses = enumerables.Map(*filter.Statuses, func(status gen.V1TaskStatus) string {
			return string(status)
		})
	}

	if filter.WorkflowIds != nil {
		result.WorkflowIds = enumerables.Map(*filter.WorkflowIds, uuid.UUID.String)
	}

	if filter.AdditionalMetadata != nil {
		result.AdditionalMetadata = *filter.AdditionalMetadata
	}

	if filter.AdditionalMetadataOperator != nil && *filter.AdditionalMetadataOperator == gen.AND {
		result.AdditionalMetadataOperator = contracts.AdditionalMetadataOperator_ADDITIONAL_METADATA_OPERATOR_AND
	}

	if filter.RunningFilter != nil {
		switch *filter.RunningFilter {
		case gen.ONWORKER:
			result.RunningFilter = contracts.RunningFilter_RUNNING_FILTER_ON_WORKER
		case gen.EVICTED:
			result.RunningFilter = contracts.RunningFilter_RUNNING_FILTER_EVICTED
		case gen.ALL:
			result.RunningFilter = contracts.RunningFilter_RUNNING_FILTER_ALL
		}
	}

	if filter.IdempotencyKeys != nil {
		result.IdempotencyKeys = *filter.IdempotencyKeys
	}

	return result
}
