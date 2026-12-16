package task

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (tc *TasksControllerImpl) runCleanup(ctx context.Context) func() {
	return func() {
		ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.runCleanup")
		defer span.End()

		tc.l.Debug().Ctx(ctx).Msgf("task controller: running cleanup")

		ctx, cancel := context.WithTimeout(ctx, 1*time.Minute)
		defer cancel()

		shouldContinue := true
		var err error

		for shouldContinue {
			shouldContinue, err = tc.repov1.Tasks().Cleanup(ctx)

			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, "could not run cleanup")
				tc.l.Error().Ctx(ctx).Err(err).Msg("could not run cleanup")
				break
			}
		}
	}
}
