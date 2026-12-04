package olap

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"

	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type fakeSpanRepo struct {
	v1.Repository
	olap *fakeSpanOLAP
}

func (r *fakeSpanRepo) OLAP() v1.OLAPRepository { return r.olap }

type fakeSpanOLAP struct {
	v1.OLAPRepository
	spans          int
	lookupEntries  int
	startedLookups int
}

func (f *fakeSpanOLAP) CreateSpans(_ context.Context, _ uuid.UUID, opts *v1.CreateSpansOpts) error {
	f.spans += len(opts.Spans)
	return nil
}

func (f *fakeSpanOLAP) CreateSpanLookupTableEntries(_ context.Context, _ uuid.UUID, opts *v1.CreateSpansOpts) error {
	f.lookupEntries += len(opts.Spans)
	return nil
}

func (f *fakeSpanOLAP) GetTaskStartedTimestamps(_ context.Context, _ uuid.UUID, _ []int64, _ []time.Time, _ []int32) ([]*sqlcv1.GetTaskStartedTimestampsRow, error) {
	f.startedLookups++
	return nil, nil
}

func TestEngineSpans_GatedOnObservability(t *testing.T) {
	ctx := context.Background()
	tenantID := uuid.New()
	runExtID := uuid.New()
	now := time.Now()

	emitters := map[string]func(tc *OLAPControllerImpl){
		"standalone task root": func(tc *OLAPControllerImpl) {
			tc.emitStandaloneTaskRootSpans(ctx, tenantID, []*v1.V1TaskWithPayload{{
				V1Task: &sqlcv1.V1Task{WorkflowRunID: runExtID, WorkflowID: uuid.New(), DisplayName: "task"},
			}})
		},
		"dag root": func(tc *OLAPControllerImpl) {
			tc.emitWorkflowRunRootSpans(ctx, tenantID, []*v1.DAGWithData{{
				V1Dag: &sqlcv1.V1Dag{ExternalID: runExtID, WorkflowID: uuid.New(), DisplayName: "dag"},
			}})
		},
		"event": func(tc *OLAPControllerImpl) {
			tc.emitEventSpans(ctx, tenantID, []*tasktypes.CreatedEventTriggerPayload{{
				Payloads: []tasktypes.CreatedEventTriggerPayloadSingleton{{
					EventExternalId:    uuid.New(),
					EventKey:           "key",
					EventSeenAt:        now,
					MaybeRunExternalId: &runExtID,
				}},
			}})
		},
		"task": func(tc *OLAPControllerImpl) {
			tc.synthesizeEngineSpans(ctx, tenantID, []engineSpanEvent{
				{taskID: 1, externalID: uuid.New(), workflowRunID: runExtID, eventType: enums.V1EventTypeOlapSENTTOWORKER, insertedAt: now, eventTimestamp: now},
				{taskID: 1, externalID: uuid.New(), workflowRunID: runExtID, eventType: enums.V1EventTypeOlapFINISHED, insertedAt: now, eventTimestamp: now},
			})
		},
	}

	for name, emit := range emitters {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/observability=%t", name, enabled), func(t *testing.T) {
				l := zerolog.Nop()
				olap := &fakeSpanOLAP{}
				tc := &OLAPControllerImpl{l: &l, repo: &fakeSpanRepo{olap: olap}, observabilityEnabled: enabled}

				emit(tc)

				if enabled {
					assert.Positive(t, olap.spans)
					assert.Equal(t, olap.spans, olap.lookupEntries)
				} else {
					assert.Zero(t, olap.spans)
					assert.Zero(t, olap.lookupEntries)
					assert.Zero(t, olap.startedLookups)
				}
			})
		}
	}
}
