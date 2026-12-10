package main

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type traceKey struct{}

var w3cPropagator = propagation.TraceContext{}

// startAgentRunSpan extracts an optional incoming W3C traceparent and opens an
// "agents.run" span linked to that parent trace context.
func startAgentRunSpan(ctx context.Context, parentTraceParent, taskID, agentName, model string) (context.Context, trace.Span) {
	parent := strings.TrimSpace(parentTraceParent)
	if parent != "" {
		ctx = w3cPropagator.Extract(ctx, propagation.MapCarrier{"traceparent": parent})
	}
	ctx = context.WithValue(ctx, traceKey{}, parent)

	attrs := []attribute.KeyValue{
		attribute.String("agent.name", agentName),
		attribute.String("agent.task_id", taskID),
	}
	if strings.TrimSpace(model) != "" {
		attrs = append(attrs, attribute.String("llm.model", strings.TrimSpace(model)))
	}
	return otel.Tracer(pluginID).Start(ctx, "agents.run", trace.WithAttributes(attrs...))
}

// TraceParentFrom injects the active OTel trace context into W3C traceparent
// format, falling back to the raw traceparent stored on ctx when using a noop tracer.
func TraceParentFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	carrier := propagation.MapCarrier{}
	w3cPropagator.Inject(ctx, carrier)
	if tp := carrier.Get("traceparent"); tp != "" {
		return tp
	}
	s, _ := ctx.Value(traceKey{}).(string)
	return s
}

func traceLogFields(ctx context.Context) (traceID, spanID string) {
	if ctx == nil {
		return "", ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return "", ""
	}
	return sc.TraceID().String(), sc.SpanID().String()
}
