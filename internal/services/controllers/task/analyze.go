package task

import (
	"context"

	"go.opentelemetry.io/otel/codes"

	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (tc *TasksControllerImpl) runAnalyze(ctx context.Context) func() {
	return func() {
		ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.runAnalyze")
		defer span.End()

		tc.l.Debug().Ctx(ctx).Msgf("analyze: running analyze on partitioned tables")

		err := tc.repov1.Tasks().AnalyzeTaskTables(ctx)

		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "could not analyze task tables")
			tc.l.Error().Ctx(ctx).Err(err).Msg("could not analyze task tables")
		}
	}
}
