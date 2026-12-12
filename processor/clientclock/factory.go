package clientclock

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/processor"
	"go.opentelemetry.io/collector/processor/processorhelper"

	"github.com/vcheesbrough/otlp-collector-oidc/processor/clientclock/internal/metadata"
)

// NewFactory returns the factory for the clientclock processor.
func NewFactory() processor.Factory {
	return processor.NewFactory(metadata.Type, createDefaultConfig,
		processor.WithTraces(createTraces, metadata.TracesStability),
		processor.WithLogs(createLogs, metadata.LogsStability))
}

// mutates tells the pipeline the processor rewrites what it is handed.
var mutates = consumer.Capabilities{MutatesData: true}

func createTraces(ctx context.Context, set processor.Settings, cfg component.Config, next consumer.Traces) (processor.Traces, error) {
	c, shutdown, err := newCorrector(set, cfg.(*Config), time.Now)
	if err != nil {
		return nil, err
	}
	return processorhelper.NewTraces(ctx, set, cfg, next, c.processTraces,
		processorhelper.WithCapabilities(mutates), processorhelper.WithShutdown(shutdown))
}

func createLogs(ctx context.Context, set processor.Settings, cfg component.Config, next consumer.Logs) (processor.Logs, error) {
	c, shutdown, err := newCorrector(set, cfg.(*Config), time.Now)
	if err != nil {
		return nil, err
	}
	return processorhelper.NewLogs(ctx, set, cfg, next, c.processLogs,
		processorhelper.WithCapabilities(mutates), processorhelper.WithShutdown(shutdown))
}

// newCorrector wires a corrector from its configuration, with the clock
// injected, and returns what releases its telemetry.
func newCorrector(set processor.Settings, cfg *Config, now func() time.Time) (*corrector, component.ShutdownFunc, error) {
	tb, err := metadata.NewTelemetryBuilder(set.TelemetrySettings)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the processor's telemetry: %w", err)
	}
	shutdown := func(context.Context) error {
		tb.Shutdown()
		return nil
	}
	return &corrector{maxOffset: cfg.MaxOffset, now: now, requests: tb.ClientclockRequests}, shutdown, nil
}
