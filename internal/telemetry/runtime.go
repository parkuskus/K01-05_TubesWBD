package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func Setup(service string, logs, traces io.Writer) (func(context.Context) error, error) {
	endpoint := strings.TrimSpace(os.Getenv("OBSERVABILITY_OTLP_ENDPOINT"))
	if endpoint != "" {
		if !localEndpoint(endpoint) {
			return nil, errors.New("OBSERVABILITY_OTLP_ENDPOINT must be a loopback HTTP origin without credentials or path")
		}
		return setupOTLP(service, endpoint, logs)
	}
	exporter, err := stdouttrace.New(stdouttrace.WithWriter(traces))
	if err != nil {
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", service))),
		sdktrace.WithBatcher(exporter),
	)
	slog.SetDefault(NewLogger(logs).With("service", service))
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Error("telemetry.export_failed", slog.Any("error", err))
	}))
	return provider.Shutdown, nil
}

func localEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "http" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		u.Host != "" && u.Path == "" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
}

func setupOTLP(service, endpoint string, logs io.Writer) (func(context.Context) error, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	traceExporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint),
		otlptracehttp.WithURLPath("/v1/traces"),
		otlptracehttp.WithTimeout(2*time.Second), otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}))
	if err != nil {
		return nil, errors.New("initialize local trace exporter")
	}
	logExporter, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(endpoint),
		otlploghttp.WithURLPath("/v1/logs"),
		otlploghttp.WithTimeout(2*time.Second), otlploghttp.WithRetry(otlploghttp.RetryConfig{Enabled: false}))
	if err != nil {
		_ = traceExporter.Shutdown(ctx)
		return nil, errors.New("initialize local log exporter")
	}
	res := resource.NewSchemaless(attribute.String("service.name", service))
	limits := sdktrace.NewSpanLimits()
	limits.AttributeValueLengthLimit = 16 * 1024
	tracer := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithSpanLimits(limits), sdktrace.WithBatcher(traceExporter,
		sdktrace.WithMaxQueueSize(512), sdktrace.WithMaxExportBatchSize(128), sdktrace.WithBatchTimeout(time.Second)))
	// Remote diagnostic attributes are bounded; the console and immutable DB
	// audit still retain exact migration SQL, including statements over 16 KiB.
	logger := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithAttributeValueLengthLimit(16*1024),
		sdklog.WithAttributeCountLimit(64), sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter,
			sdklog.WithMaxQueueSize(512), sdklog.WithExportMaxBatchSize(128), sdklog.WithExportInterval(time.Second))))
	// Share the console handler's writer lock, and redact/enrich once before
	// dispatching to both outputs. Keep the explicit SQL audit field intact.
	console := consoleHandler(logs)
	slog.SetDefault(slog.New(&contextHandler{next: slog.NewMultiHandler(console,
		otelslog.NewHandler("teras-data", otelslog.WithLoggerProvider(logger)))}).With("service", service))
	otel.SetTracerProvider(tracer)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	// Export failures go only to console: exporting this diagnostic back to the
	// failed collector would create a self-sustaining log loop.
	errorLogger := slog.New(&contextHandler{next: console})
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
		errorLogger.Error("telemetry.export_failed", "status", "UNAVAILABLE")
	}))
	return func(ctx context.Context) error {
		return errors.Join(tracer.Shutdown(ctx), logger.Shutdown(ctx))
	}, nil
}
