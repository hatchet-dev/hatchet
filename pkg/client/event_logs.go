package client

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventcontracts "github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
)

const (
	maxLogBatchLines = 100

	// stays well under gRPC's default 4 MiB message limit; a larger line is still sent on its own
	maxLogBatchBytes = 3 * 1024 * 1024

	// lines waiting to be sent; a line that finds the queue full is dropped
	maxQueuedLogs = 1000

	logSendTimeout  = 30 * time.Second
	logFlushTimeout = 5 * time.Second
)

func (a *eventClientImpl) QueueLog(taskRunId, msg string, level *string, taskRetryCount *int32, createdAt *timestamppb.Timestamp) {
	line := &eventcontracts.PutLogRequest{
		CreatedAt:         createdAt,
		TaskRunExternalId: taskRunId,
		Message:           msg,
		Level:             level,
		TaskRetryCount:    taskRetryCount,
	}

	a.logsMu.Lock()
	defer a.logsMu.Unlock()

	if len(a.logQueue) >= maxQueuedLogs {
		a.l.Warn().Msg("log queue is full, dropping log message")
		return
	}

	a.logQueue = append(a.logQueue, line)

	if a.logsIdle == nil {
		a.logsIdle = make(chan struct{})
		go a.drainLogs(a.logsIdle)
	}
}

// drainLogs sends queued lines until the queue is empty, so lines queued while one batch is in
// flight go out together in the next.
func (a *eventClientImpl) drainLogs(idle chan struct{}) {
	for {
		a.logsMu.Lock()

		if len(a.logQueue) == 0 {
			a.logQueue = nil
			a.logsIdle = nil
			close(idle)
			a.logsMu.Unlock()

			return
		}

		n, size := 1, proto.Size(a.logQueue[0])

		for n < len(a.logQueue) && n < maxLogBatchLines {
			lineSize := proto.Size(a.logQueue[n])

			if size+lineSize > maxLogBatchBytes {
				break
			}

			size += lineSize
			n++
		}

		batch := a.logQueue[:n:n]
		a.logQueue = a.logQueue[n:]

		a.logsMu.Unlock()

		a.sendLogs(batch)
	}
}

// sendLogs sends a batch in one BulkPutLog call, or one PutLog call per line to an engine that
// predates BulkPutLog.
func (a *eventClientImpl) sendLogs(batch []*eventcontracts.PutLogRequest) {
	if !a.bulkPutLogUnsupported.Load() {
		ctx, cancel := context.WithTimeout(context.Background(), logSendTimeout)
		res, err := a.client.BulkPutLog(a.ctx.newContext(ctx), &eventcontracts.BulkPutLogRequest{Logs: batch})
		cancel()

		switch {
		case status.Code(err) == codes.Unimplemented:
			// nothing was stored, so the batch goes out again below
			a.bulkPutLogUnsupported.Store(true)
		case err != nil:
			a.l.Error().Err(err).Msgf("could not send %d log lines", len(batch))
			return
		default:
			if res.RejectedCount > 0 {
				a.l.Warn().Msgf("hatchet rejected %d of %d log lines: %s", res.RejectedCount, len(batch), res.RejectedReason)
			}

			return
		}
	}

	for _, line := range batch {
		ctx, cancel := context.WithTimeout(context.Background(), logSendTimeout)
		_, err := a.client.PutLog(a.ctx.newContext(ctx), line)
		cancel()

		if err != nil {
			a.l.Error().Err(err).Msg("could not send log line")
		}
	}
}

// flushLogs waits until every queued line has been sent or ctx is done.
func (a *eventClientImpl) flushLogs(ctx context.Context) error {
	a.logsMu.Lock()
	idle := a.logsIdle
	a.logsMu.Unlock()

	if idle == nil {
		return nil
	}

	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
