package workflows

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// workflowUpdateV2 pauses or resumes a v2 definition: every version of its name and its steps.
func (t *WorkflowService) workflowUpdateV2(ctx context.Context, tenantID uuid.UUID, row *sqlcv2.V2TaskVersion, request gen.WorkflowUpdateRequestObject) (gen.WorkflowUpdateResponseObject, error) {
	if request.Body == nil {
		return gen.WorkflowUpdate400JSONResponse(apierrors.NewAPIErrors("the request body must be non-null")), nil
	}

	if request.Body.Pause != nil {
		opts, err := pauseOptsV2(*request.Body.Pause)

		if err != nil {
			return gen.WorkflowUpdate400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
		}

		if err := t.config.V2.Views().PauseTaskVersions(ctx, tenantID, row.Namespace, row.Name, opts); err != nil {
			return nil, fmt.Errorf("could not update workflow pause state: %w", err)
		}
	}

	updated, err := t.config.V2.Configs().GetRow(ctx, row.ID)

	if err != nil {
		return nil, err
	}

	if updated == nil {
		updated = row
	}

	return gen.WorkflowUpdate200JSONResponse(workflowV2(updated)), nil
}

func pauseOptsV2(request gen.PauseWorkflowRequest) (repov2.PauseTaskVersionOpts, error) {
	isPaused, err := extractIsPaused(request)

	if err != nil {
		return repov2.PauseTaskVersionOpts{}, err
	}

	if !isPaused {
		return repov2.PauseTaskVersionOpts{}, nil
	}

	pause, err := request.AsPauseWorkflowRequestPause()

	if err != nil {
		return repov2.PauseTaskVersionOpts{}, err
	}

	ttl, err := parseQueueTTL(pause.PausedWorkflowQueueTTL)

	if err != nil {
		return repov2.PauseTaskVersionOpts{}, err
	}

	return repov2.PauseTaskVersionOpts{
		Paused:            true,
		QueueTTL:          ttl,
		CronBehavior:      pausedBehaviorV2(pause.PausedWorkflowCronRunQueueBehavior),
		ScheduledBehavior: pausedBehaviorV2(pause.PausedWorkflowScheduledRunQueueBehavior),
	}, nil
}

// pausedBehaviorV2 is the API's behavior as v2 spells it: a dropped run is skipped.
func pausedBehaviorV2(b gen.WorkflowPauseScheduledCronRunQueueBehavior) sqlcv2.V2PausedQueueBehavior {
	if b == enums.WorkflowPauseQueueBehaviorDROP {
		return sqlcv2.V2PausedQueueBehaviorSKIP
	}

	return sqlcv2.V2PausedQueueBehaviorQUEUE
}

// parseQueueTTL reads the API's queue TTL: a Go duration that may lead with days ("1d7h30m");
// empty is no limit.
func parseQueueTTL(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}

	var days int

	if n, err := fmt.Sscanf(s, "%dd", &days); err == nil && n == 1 {
		rest := s[len(fmt.Sprintf("%dd", days)):]

		if rest == "" {
			return time.Duration(days) * 24 * time.Hour, nil
		}

		d, err := time.ParseDuration(rest)

		if err != nil {
			return 0, fmt.Errorf("invalid queue TTL %q: %w", s, err)
		}

		return time.Duration(days)*24*time.Hour + d, nil
	}

	d, err := time.ParseDuration(s)

	if err != nil {
		return 0, fmt.Errorf("invalid queue TTL %q: %w", s, err)
	}

	return d, nil
}

// workflowV2 is a v2 definition in the API's shape, as the v2 workflow list shows it.
func workflowV2(row *sqlcv2.V2TaskVersion) gen.Workflow {
	paused := row.PausedAt.Valid

	return gen.Workflow{
		Metadata: gen.APIResourceMeta{Id: row.ID.String(), CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time},
		Name:     row.Name,
		TenantId: row.TenantID.String(),
		IsPaused: &paused,
	}
}
