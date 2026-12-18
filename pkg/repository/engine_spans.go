package repository

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
)

// The engine's own spans of a run's lifecycle (hatchet.engine.*) and the ids they are keyed by. Both
// engines derive them the same way, from the run id and attempt, so that a span written twice is the
// same row and the SDK's spans, which name the run in their attributes, land in the same trace.

// EngineSpanWorkflowRun is the root span of a workflow run (a DAG run, a standalone task, a spawned
// child), EngineSpanQueued the time a task attempt waited for a worker, EngineSpanStepRun the attempt's
// execution, EngineSpanEvent a user event that triggered a run, EngineSpanEventEmitted a user event a
// task pushed.
const (
	EngineSpanWorkflowRun  = "hatchet.engine.workflow_run"
	EngineSpanQueued       = "hatchet.engine.queued"
	EngineSpanStepRun      = "hatchet.engine.start_step_run"
	EngineSpanEvent        = "hatchet.engine.event"
	EngineSpanEventEmitted = "hatchet.engine.event_emitted"
)

// EngineSpanScope is the instrumentation scope and service name of the engine's spans.
const EngineSpanScope = "hatchet-engine"

// EngineResourceAttributes is the resource of every engine span.
var EngineResourceAttributes = mustJSON(map[string]string{"service.name": EngineSpanScope})

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)

	if err != nil {
		panic(err)
	}

	return b
}

// NewEngineSpan is an engine span: INTERNAL, OK unless the caller says otherwise, with the engine's
// resource and scope.
func NewEngineSpan(tenantID uuid.UUID, name string, traceID, spanID, parentSpanID []byte, start, end uint64, attrs []byte) *SpanData {
	return &SpanData{
		TenantID:             tenantID,
		TraceID:              traceID,
		SpanID:               spanID,
		ParentSpanID:         parentSpanID,
		Name:                 name,
		Kind:                 tracev1.Span_SPAN_KIND_INTERNAL,
		StartTimeUnixNano:    start,
		EndTimeUnixNano:      end,
		StatusCode:           tracev1.Status_STATUS_CODE_OK,
		Attributes:           attrs,
		ResourceAttributes:   EngineResourceAttributes,
		InstrumentationScope: EngineSpanScope,
	}
}

// DeriveEventSpanID is the span id of the event span of one (event, triggered run) pair.
func DeriveEventSpanID(eventID, workflowRunID uuid.UUID) []byte {
	return DeriveIDBytes(8, []byte("hatchet-engine-evt-span:"), eventID[:], workflowRunID[:])
}

// DeriveStepRunSpanID is the span id of a task attempt's span of the given kind ("queued", "step_run").
func DeriveStepRunSpanID(taskID uuid.UUID, attempt int32, kind string) []byte {
	rc := make([]byte, 4)
	binary.BigEndian.PutUint32(rc, uint32(attempt)) // nolint:gosec
	return DeriveIDBytes(8, []byte("hatchet-engine-sr-span:"), taskID[:], rc, []byte(kind))
}

// TraceIDFromTraceparent is the trace id of the W3C traceparent an SDK injected into a run's or an
// event's additional metadata, nil when there is none.
func TraceIDFromTraceparent(additionalMetadata []byte) []byte {
	return traceparentPart(additionalMetadata, 1, 32)
}

// SpanIDFromTraceparent is the parent span id of that traceparent (the SDK's producer span), nil when
// there is none.
func SpanIDFromTraceparent(additionalMetadata []byte) []byte {
	return traceparentPart(additionalMetadata, 2, 16)
}

func traceparentPart(additionalMetadata []byte, part, hexLen int) []byte {
	if len(additionalMetadata) == 0 {
		return nil
	}

	var meta map[string]interface{}

	if err := json.Unmarshal(additionalMetadata, &meta); err != nil {
		return nil
	}

	tp, _ := meta["traceparent"].(string)

	if tp == "" {
		return nil
	}

	parts := strings.Split(tp, "-")

	if len(parts) != 4 || len(parts[part]) != hexLen {
		return nil
	}

	b, err := hex.DecodeString(parts[part])

	if err != nil {
		return nil
	}

	return b
}
