package runtoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
)

var ErrRunEnded = errors.New("the run that owns this token has ended")

func CheckOwningRun(ctx context.Context, repo v1.Repository, principal pkgauthz.TokenPrincipal) error {
	if principal.Kind != pkgauthz.RunToken || principal.Run == nil || principal.TenantID == nil {
		return nil
	}

	alive, err := repo.APIToken().CacheRunAlive(principal.TokenID, func() (bool, error) {
		return tokenUsable(ctx, repo, *principal.TenantID, principal.TokenID, principal.Run.RunID)
	})

	if err != nil {
		return fmt.Errorf("could not check the run that owns the token: %w", err)
	}

	if alive {
		return nil
	}

	return ErrRunEnded
}

func tokenUsable(ctx context.Context, repo v1.Repository, tenantId, tokenId, runId uuid.UUID) (bool, error) {
	token, err := repo.APIToken().GetAPITokenById(ctx, tokenId)

	if err != nil || token.Revoked {
		return false, err
	}

	ids := []uuid.UUID{runId}

	tasks, err := repo.Tasks().FlattenExternalIds(ctx, tenantId, ids)

	if err != nil || len(tasks) == 0 {
		return false, err
	}

	finalized, err := repo.Tasks().ListFinalizedWorkflowRuns(ctx, tenantId, ids)

	return len(finalized) == 0, err
}

func Authorize(ctx context.Context, repo v1.Repository, tenantId uuid.UUID, workflowName string, isChild bool) ([]byte, error) {
	principal, ok := pkgauthz.PrincipalFrom(ctx).(pkgauthz.TokenPrincipal)

	if !ok || principal.Kind != pkgauthz.RunToken {
		return nil, nil
	}

	rc := principal.Run

	if rc == nil || principal.TenantID == nil || *principal.TenantID != tenantId {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("run token is not bound to this tenant"))
	}

	if isChild {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("a sandbox cannot spawn child runs"))
	}

	if !rc.MayRun(workflowName) {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("this sandbox was not granted workflow %s", workflowName))
	}

	workflow, err := repo.Workflows().GetWorkflowByName(ctx, tenantId, workflowName)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("workflow %s not found", workflowName))
		}

		return nil, fmt.Errorf("could not get workflow: %w", err)
	}

	version, err := repo.Workflows().GetLatestWorkflowVersion(ctx, tenantId, workflow.ID)

	if err != nil {
		return nil, fmt.Errorf("could not get workflow version: %w", err)
	}

	if !version.WorkflowVersion.RequiresAuth {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("workflow %s is not registered with requires_auth, so a sandbox cannot trigger it", workflowName))
	}

	if rc.MaxRuns > 0 {
		count, err := repo.APIToken().IncrementSpawnCount(ctx, tenantId, principal.TokenID)

		if err != nil {
			return nil, fmt.Errorf("could not count the run: %w", err)
		}

		if count > rc.MaxRuns {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("this sandbox has used all %d runs it was granted", rc.MaxRuns))
		}
	}

	return json.Marshal(rc.AuthContext(principal.TokenID))
}
