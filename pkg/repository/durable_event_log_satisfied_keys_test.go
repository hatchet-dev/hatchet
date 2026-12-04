//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestSatisfiedKeysFromMatchData(t *testing.T) {
	for name, tc := range map[string]struct {
		data string
		want string
	}{
		"one condition":            {`{"CREATE":{"approved":[{"ok":true}]}}`, `["approved"]`},
		"sorted across actions":    {`{"CREATE":{"timeout":[{}]},"QUEUE":{"approved":[{}],"timeout":[{}]}}`, `["approved","timeout"]`},
		"no satisfied conditions":  {`{"CREATE":{}}`, `[]`},
		"no aggregated conditions": {`{}`, `[]`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := satisfiedKeysFromMatchData([]byte(tc.data))
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(got))
		})
	}

	_, err := satisfiedKeysFromMatchData([]byte(`not json`))
	require.Error(t, err)
}

func TestDurableOrWaitRecordsSatisfiedKeys(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()
	tenantID := uuid.New()
	repos := newUserEventScopeTestRepositories(t, pool)
	task := createUserEventScopeTestTask(t, ctx, repos, tenantID, 401)

	eventKey := "report:approved"
	sleepFor := "10m"
	orGroupID := uuid.New()

	result, err := repos.durable.IngestDurableTaskEvent(ctx, IngestDurableTaskEventOpts{
		BaseIngestEventOpts: &BaseIngestEventOpts{
			Task:            task,
			Kind:            enums.V1DurableEventLogKindWAITFOR,
			InvocationCount: 1,
			TenantId:        tenantID,
		},
		WaitFor: &IngestWaitForOpts{WaitForConditions: []CreateExternalSignalConditionOpt{
			{
				Kind:            CreateExternalSignalConditionKindUSEREVENT,
				ReadableDataKey: "approved",
				OrGroupId:       orGroupID,
				UserEventKey:    &eventKey,
				Expression:      "true",
			},
			{
				Kind:            CreateExternalSignalConditionKindSLEEP,
				ReadableDataKey: "timeout",
				OrGroupId:       orGroupID,
				SleepFor:        &sleepFor,
			},
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, result.WaitForResult)
	require.False(t, result.WaitForResult.IsSatisfied)

	entry := getSatisfiedKeysTestEntry(t, ctx, repos, task, result.WaitForResult.NodeId, result.WaitForResult.BranchId)
	require.Nil(t, entry.SatisfiedKeys)

	var waitData WaitData
	require.NoError(t, json.Unmarshal(entry.WaitData, &waitData))
	require.Len(t, waitData.OrGroups, 1)
	require.ElementsMatch(t, []string{"approved", "timeout"}, []string{
		waitData.OrGroups[0].Conditions[0].ReadableDataKey,
		waitData.OrGroups[0].Conditions[1].ReadableDataKey,
	})

	matched, err := repos.matches.ProcessUserEventMatches(ctx, tenantID, []CandidateEventMatch{{
		ID:             uuid.New(),
		EventTimestamp: time.Now().UTC(),
		Key:            eventKey,
		Data:           []byte(`{"approver":"ops"}`),
	}})
	require.NoError(t, err)
	require.Len(t, matched.SatisfiedDurableEventLogEntries, 1)

	entry = getSatisfiedKeysTestEntry(t, ctx, repos, task, result.WaitForResult.NodeId, result.WaitForResult.BranchId)
	require.True(t, entry.IsSatisfied)
	require.Equal(t, []string{"approved"}, entry.SatisfiedKeys)
}

func getSatisfiedKeysTestEntry(t *testing.T, ctx context.Context, repos userEventScopeTestRepositories, task *sqlcv1.FlattenExternalIdsRow, nodeID, branchID int64) *sqlcv1.V1DurableEventLogEntry {
	t.Helper()

	entry, err := repos.shared.queries.GetDurableEventLogEntry(ctx, repos.shared.pool.ForShared(), sqlcv1.GetDurableEventLogEntryParams{
		Durabletaskid:         task.ID,
		Durabletaskinsertedat: task.InsertedAt,
		Nodeid:                nodeID,
		Branchid:              branchID,
	})
	require.NoError(t, err)

	return entry
}
