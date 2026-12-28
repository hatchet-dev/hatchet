package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// GetRunDetails serves a v2 run, which the Python SDK's run() and result() poll
// once a second. In phase 1 a run is one task, so task_runs has one entry, keyed by the task's name
// as the SDKs know it (repov2.TaskName, v1's step readable id). The input and the additional metadata are the TASK_CREATED
// event's body and header, a completed run's output the body of its final event, each read by
// primary key; the row statuses of a live run fold into the proto's QUEUED or RUNNING. A run token
// is refused: v1 admits one through the run's auth context, which v2 runs do not carry yet.
func (s *AdminService) GetRunDetails(ctx context.Context, tenantID uuid.UUID, req *contracts.GetRunDetailsRequest) (*contracts.GetRunDetailsResponse, error) {
	runID, err := uuid.Parse(req.ExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid external id"))
	}

	if principal, ok := pkgauthz.PrincipalFrom(ctx).(pkgauthz.TokenPrincipal); ok && principal.Kind == pkgauthz.RunToken {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("this run token did not trigger that run"))
	}

	runs, err := s.repo.Views().LookupRuns(ctx, tenantID, []uuid.UUID{runID})

	if err != nil {
		return nil, err
	}

	if len(runs) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("workflow run not found"))
	}

	run := runs[0]

	place, err := s.repo.Partitions().Resolve(ctx, tenantID, run.Namespace)

	if err != nil {
		return nil, err
	}

	header, input, err := s.repo.Views().ReadEvent(ctx, place.TenantNamespaceID, run.Chunks, run.ID, run.CreatedEventID)

	if err != nil {
		return nil, fmt.Errorf("could not read the run's input: %w", err)
	}

	var created repov2.TaskCreatedHeader

	if err := json.Unmarshal(header, &created); err != nil {
		return nil, fmt.Errorf("could not decode the run's header: %w", err)
	}

	// the action id of the header, not of the version row, which a registration rewrites in place
	name := repov2.TaskName(run.DisplayName, created.ActionID)
	status := contracts.RunStatus_QUEUED
	detail := &contracts.TaskRunDetail{ExternalId: run.ID.String(), ReadableId: name}

	switch {
	case run.Final != nil:
		switch run.Final.Status {
		case repov2.TaskFinalStatusCompleted:
			status = contracts.RunStatus_COMPLETED

			// the final event is in the last chunk, or the one before it
			chunks := slices.Clone(run.Chunks)
			slices.Reverse(chunks)

			_, output, err := s.repo.Views().ReadEvent(ctx, place.TenantNamespaceID, chunks, run.ID, run.Final.EventID)

			if err != nil {
				return nil, fmt.Errorf("could not read the run's output: %w", err)
			}

			detail.Output = repov2.UnwrapOutput(output, name, run.DisplayName)
		case repov2.TaskFinalStatusFailed:
			status = contracts.RunStatus_FAILED
			detail.Error = run.Final.ErrorMessage
		case repov2.TaskFinalStatusCancelled:
			status = contracts.RunStatus_CANCELLED
			detail.Error = run.Final.ErrorMessage
		}
	case run.Status == string(sqlcv2.V2RunActiveStatusASSIGNED), run.Status == string(sqlcv2.V2RunActiveStatusRUNNING):
		status = contracts.RunStatus_RUNNING
	}

	detail.Status = status

	return &contracts.GetRunDetailsResponse{
		Input:              input,
		AdditionalMetadata: []byte(created.AdditionalMetadata),
		TaskRuns:           map[string]*contracts.TaskRunDetail{name: detail},
		Status:             status,
		Done:               run.Final != nil,
	}, nil
}
