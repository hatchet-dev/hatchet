package otelcol

import (
	"context"
	"fmt"

	"github.com/rs/zerolog"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"

	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/o11yusage"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// OTelCollector is the standard OTLP TraceService, which the engine serves for OTel SDK
// compatibility.
type OTelCollector interface {
	Export(ctx context.Context, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error)
}

type OTelCollectorOpt func(*OTelCollectorOpts)

type OTelCollectorOpts struct {
	repo         repository.Repository
	l            *zerolog.Logger
	maxBatchSize int
	a            analytics.Analytics
	o11yUsage    *o11yusage.Aggregator
	repov2       repov2.Repository
}

func WithRepository(r repository.Repository) OTelCollectorOpt {
	return func(opts *OTelCollectorOpts) {
		opts.repo = r
	}
}

func WithRepositoryV2(r repov2.Repository) OTelCollectorOpt {
	return func(opts *OTelCollectorOpts) {
		opts.repov2 = r
	}
}

func WithLogger(l *zerolog.Logger) OTelCollectorOpt {
	return func(opts *OTelCollectorOpts) {
		opts.l = l
	}
}

func WithMaxBatchSize(n int) OTelCollectorOpt {
	return func(opts *OTelCollectorOpts) {
		opts.maxBatchSize = n
	}
}

func WithAnalytics(a analytics.Analytics) OTelCollectorOpt {
	return func(opts *OTelCollectorOpts) {
		opts.a = a
	}
}

func WithO11yUsage(agg *o11yusage.Aggregator) OTelCollectorOpt {
	return func(opts *OTelCollectorOpts) {
		opts.o11yUsage = agg
	}
}

func NewOTelCollector(fs ...OTelCollectorOpt) (OTelCollector, error) {
	opts := &OTelCollectorOpts{}

	for _, f := range fs {
		f(opts)
	}

	if opts.repo == nil {
		return nil, fmt.Errorf("repository is required. use WithRepository")
	}

	if opts.l == nil {
		return nil, fmt.Errorf("logger is required. use WithLogger")
	}

	if opts.a == nil {
		opts.a = analytics.NoOpAnalytics{}
	}

	newLogger := opts.l.With().Str("service", "otel-collector").Logger()

	return &otelCollectorImpl{
		repo:         opts.repo,
		l:            &newLogger,
		maxBatchSize: opts.maxBatchSize,
		a:            opts.a,
		o11yUsage:    opts.o11yUsage,
		repov2:       opts.repov2,
	}, nil
}
