package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"scenery.sh/internal/devdash"
	"scenery.sh/internal/devreport"
)

var victoriaExportClient = &http.Client{Timeout: telemetryExportTimeout}

const sceneryRequestDurationMetricName = "scenery_request_duration_seconds"

func postVictoriaProtobuf(ctx context.Context, endpoint string, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := victoriaExportClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return errors.New(resp.Status)
	}
	return nil
}

func traceEventName(event *devdash.TraceEvent) string {
	for key := range event.Event {
		switch key {
		case "span_start", "span_end":
			continue
		default:
			return "scenery." + key
		}
	}
	return "scenery.event"
}

func buildOTLPTraceProto(summary *devdash.TraceSummary, events []*devdash.TraceEvent) []byte {
	start := uint64(summary.StartedAt.UTC().UnixNano())
	end := uint64(summary.StartedAt.Add(time.Duration(summary.DurationNanos)).UTC().UnixNano())
	span := protoBytes(1, mustHexBytes(validOTLPTraceID(summary.TraceID)))
	span = append(span, protoBytes(2, mustHexBytes(validOTLPSpanID(summary.SpanID)))...)
	if summary.ParentSpanID != nil {
		if parent := mustHexBytes(validOTLPSpanID(*summary.ParentSpanID)); len(parent) > 0 {
			span = append(span, protoBytes(4, parent)...)
		}
	}
	span = append(span, protoString(5, traceSpanName(summary))...)
	span = append(span, protoVarint(6, traceOTLPKind(summary.Type))...)
	span = append(span, protoFixed64(7, start)...)
	span = append(span, protoFixed64(8, end)...)
	for _, attr := range traceSummaryAttributePairs(summary) {
		span = append(span, protoMessage(9, protoKeyValue(attr.Key, attr.Value))...)
	}
	for _, event := range events {
		if event == nil || event.EventTime.IsZero() {
			continue
		}
		evt := protoFixed64(1, uint64(event.EventTime.UTC().UnixNano()))
		evt = append(evt, protoString(2, traceEventName(event))...)
		for _, attr := range traceEventAttributePairs(event) {
			evt = append(evt, protoMessage(3, protoKeyValue(attr.Key, attr.Value))...)
		}
		span = append(span, protoMessage(11, evt)...)
	}
	if summary.IsError {
		// Span.status = 15; Status.code = 3; STATUS_CODE_ERROR = 2.
		// Status.message is field 2 (string); a varint on field 2 is invalid OTLP.
		span = append(span, protoMessage(15, protoVarint(3, 2))...)
	}

	scopeSpans := protoMessage(1, protoInstrumentationScope())
	scopeSpans = append(scopeSpans, protoMessage(2, span)...)
	resourceSpans := protoMessage(1, protoResource(summary.AppID))
	resourceSpans = append(resourceSpans, protoMessage(2, scopeSpans)...)
	return protoMessage(1, resourceSpans)
}

func buildOTLPLogProto(event *devdash.LogEvent) []byte {
	record := protoFixed64(1, uint64(event.Timestamp.UTC().UnixNano()))
	record = append(record, protoVarint(2, logSeverityNumber(event.Level))...)
	record = append(record, protoString(3, strings.ToUpper(event.Level))...)
	record = append(record, protoMessage(5, protoAnyValue(event.Message))...)
	for _, attr := range logAttributePairs(event) {
		record = append(record, protoMessage(6, protoKeyValue(attr.Key, attr.Value))...)
	}
	if traceID := mustHexBytes(validOTLPTraceID(event.TraceID)); len(traceID) > 0 {
		record = append(record, protoBytes(9, traceID)...)
	}
	if spanID := mustHexBytes(validOTLPSpanID(event.SpanID)); len(spanID) > 0 {
		record = append(record, protoBytes(10, spanID)...)
	}

	scopeLogs := protoMessage(1, protoInstrumentationScope())
	scopeLogs = append(scopeLogs, protoMessage(2, record)...)
	resourceLogs := protoMessage(1, protoResource(event.AppID))
	resourceLogs = append(resourceLogs, protoMessage(2, scopeLogs)...)
	return protoMessage(1, resourceLogs)
}

func buildOTLPMetricProto(summary *devdash.TraceSummary) []byte {
	point := protoFixed64(3, uint64(summary.StartedAt.Add(time.Duration(summary.DurationNanos)).UTC().UnixNano()))
	point = append(point, protoDouble(4, float64(summary.DurationNanos)/float64(time.Second))...)
	for _, attr := range metricAttributePairs(summary) {
		point = append(point, protoMessage(7, protoKeyValue(attr.Key, attr.Value))...)
	}
	gauge := protoMessage(1, point)
	metric := protoString(1, sceneryRequestDurationMetricName)
	metric = append(metric, protoString(2, "scenery request duration")...)
	metric = append(metric, protoString(3, "s")...)
	metric = append(metric, protoMessage(5, gauge)...)
	scopeMetrics := protoMessage(1, protoInstrumentationScope())
	scopeMetrics = append(scopeMetrics, protoMessage(2, metric)...)
	resourceMetrics := protoMessage(1, protoResource(summary.AppID))
	resourceMetrics = append(resourceMetrics, protoMessage(2, scopeMetrics)...)
	return protoMessage(1, resourceMetrics)
}

func buildOTLPGaugeProto(sample *devreport.MetricEvent) []byte {
	point := protoFixed64(3, uint64(sample.Timestamp.UTC().UnixNano()))
	point = append(point, protoDouble(4, sample.Value)...)
	for _, attr := range []otlpAttribute{
		{Key: "scenery_app", Value: sample.AppID},
		{Key: "scenery_session_id", Value: sample.SessionID},
		{Key: "trace_id", Value: sample.TraceID},
		{Key: "span_id", Value: sample.SpanID},
		{Key: "parent_span_id", Value: sample.ParentSpanID},
		{Key: "invocation_id", Value: sample.InvocationID},
		{Key: "execution_id", Value: sample.ExecutionID},
		{Key: "generation", Value: strconv.FormatUint(sample.Generation, 10)},
		{Key: "module", Value: sample.Module},
		{Key: "runtime", Value: sample.Runtime},
		{Key: "service", Value: sample.Service},
		{Key: "operation", Value: sample.Operation},
		{Key: "duration_ms", Value: sample.DurationMS},
		{Key: "error_code", Value: sample.ErrorCode},
	} {
		if attr.Value != "" {
			point = append(point, protoMessage(7, protoKeyValue(attr.Key, attr.Value))...)
		}
	}
	metric := protoString(1, sample.Name)
	if sample.Unit != "" {
		metric = append(metric, protoString(3, sample.Unit)...)
	}
	metric = append(metric, protoMessage(5, protoMessage(1, point))...)
	scope := append(protoMessage(1, protoInstrumentationScope()), protoMessage(2, metric)...)
	resource := append(protoMessage(1, protoResource(sample.AppID)), protoMessage(2, scope)...)
	return protoMessage(1, resource)
}

func traceEventAttributePairs(event *devdash.TraceEvent) []otlpAttribute {
	attrs := []otlpAttribute{{Key: "scenery.event_id", Value: event.EventID}}
	if event.SessionID != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.session_id", Value: event.SessionID})
	}
	if event.AppRootHash != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.app_root_hash", Value: event.AppRootHash})
	}
	if event.Branch != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.branch", Value: event.Branch})
	}
	if event.Worktree != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.worktree", Value: event.Worktree})
	}
	if len(event.Event) > 0 {
		attrs = append(attrs, otlpAttribute{Key: "scenery.event", Value: event.Event})
	}
	return attrs
}

type otlpAttribute struct {
	Key   string
	Value any
}

func resourceAttributePairs(appID string) []otlpAttribute {
	return []otlpAttribute{
		{Key: "service.name", Value: appID},
		{Key: "telemetry.sdk.name", Value: "scenery"},
		{Key: "telemetry.sdk.language", Value: "go"},
	}
}

func traceSummaryAttributePairs(summary *devdash.TraceSummary) []otlpAttribute {
	attrs := []otlpAttribute{
		{Key: "scenery.application_id", Value: summary.AppID},
		{Key: "scenery.trace.type", Value: summary.Type},
		{Key: "scenery.is_root", Value: summary.IsRoot},
		{Key: "scenery.is_error", Value: summary.IsError},
		{Key: "scenery.service", Value: summary.ServiceName},
	}
	if summary.SessionID != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.session_id", Value: summary.SessionID})
	}
	if summary.AppRootHash != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.app_root_hash", Value: summary.AppRootHash})
	}
	if summary.Branch != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.branch", Value: summary.Branch})
	}
	if summary.Worktree != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.worktree", Value: summary.Worktree})
	}
	if summary.EndpointName != nil {
		attrs = append(attrs, otlpAttribute{Key: "scenery.endpoint", Value: *summary.EndpointName})
	}
	if summary.MessageID != nil {
		attrs = append(attrs, otlpAttribute{Key: "scenery.message_id", Value: *summary.MessageID})
	}
	if summary.Generation != 0 {
		attrs = append(attrs, otlpAttribute{Key: "scenery.generation", Value: strconv.FormatUint(summary.Generation, 10)})
	}
	if summary.BuildInputDigest != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.build_input_digest", Value: summary.BuildInputDigest})
	}
	for _, attr := range []otlpAttribute{
		{Key: "invocation_id", Value: summary.InvocationID},
		{Key: "execution_id", Value: summary.ExecutionID},
		{Key: "module", Value: summary.Module},
		{Key: "runtime", Value: summary.Runtime},
		{Key: "error_code", Value: summary.ErrorCode},
	} {
		if attr.Value != "" {
			attrs = append(attrs, attr)
		}
	}
	return attrs
}

func metricAttributePairs(summary *devdash.TraceSummary) []otlpAttribute {
	attrs := []otlpAttribute{
		{Key: "scenery_app", Value: summary.AppID},
		{Key: "scenery_trace_type", Value: summary.Type},
		{Key: "scenery_is_root", Value: summary.IsRoot},
		{Key: "scenery_is_error", Value: summary.IsError},
		{Key: "scenery_service", Value: summary.ServiceName},
	}
	if summary.SessionID != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery_session_id", Value: summary.SessionID})
	}
	if summary.AppRootHash != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery_app_root_hash", Value: summary.AppRootHash})
	}
	if summary.Branch != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery_branch", Value: summary.Branch})
	}
	if summary.Worktree != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery_worktree", Value: summary.Worktree})
	}
	if summary.EndpointName != nil {
		attrs = append(attrs, otlpAttribute{Key: "scenery_endpoint", Value: *summary.EndpointName})
	}
	if summary.MessageID != nil {
		attrs = append(attrs, otlpAttribute{Key: "scenery_message_id", Value: *summary.MessageID})
	}
	return attrs
}

func logAttributePairs(event *devdash.LogEvent) []otlpAttribute {
	attrs := []otlpAttribute{{Key: "scenery.application_id", Value: event.AppID}}
	if event.SessionID != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.session_id", Value: event.SessionID})
	}
	if event.AppRootHash != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.app_root_hash", Value: event.AppRootHash})
	}
	if event.Branch != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.branch", Value: event.Branch})
	}
	if event.Worktree != "" {
		attrs = append(attrs, otlpAttribute{Key: "scenery.worktree", Value: event.Worktree})
	}
	for _, attr := range []otlpAttribute{
		{Key: "invocation_id", Value: event.InvocationID},
		{Key: "execution_id", Value: event.ExecutionID},
		{Key: "module", Value: event.Module},
		{Key: "runtime", Value: event.Runtime},
		{Key: "parent_span_id", Value: event.ParentSpanID},
		{Key: "service", Value: event.Service},
		{Key: "operation", Value: event.Operation},
	} {
		if attr.Value != "" {
			attrs = append(attrs, attr)
		}
	}
	if event.Generation != 0 {
		attrs = append(attrs, otlpAttribute{Key: "generation", Value: strconv.FormatUint(event.Generation, 10)})
	}
	for key, value := range event.Attrs {
		attrs = append(attrs, otlpAttribute{Key: "scenery.log." + key, Value: value})
	}
	return attrs
}

func traceSpanName(summary *devdash.TraceSummary) string {
	if summary.EndpointName != nil && *summary.EndpointName != "" {
		if summary.ServiceName != "" {
			return summary.ServiceName + "." + *summary.EndpointName
		}
		return *summary.EndpointName
	}
	if summary.ServiceName != "" {
		return summary.ServiceName
	}
	return "scenery.request"
}

func validOTLPTraceID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != 32 || !isLowerHex(value) || value == "00000000000000000000000000000000" {
		return ""
	}
	return value
}

func validOTLPSpanID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != 16 || !isLowerHex(value) || value == "0000000000000000" {
		return ""
	}
	return value
}

func isLowerHex(value string) bool {
	for _, ch := range value {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func protoResource(appID string) []byte {
	var out []byte
	for _, attr := range resourceAttributePairs(appID) {
		out = append(out, protoMessage(1, protoKeyValue(attr.Key, attr.Value))...)
	}
	return out
}

func protoInstrumentationScope() []byte {
	out := protoString(1, "scenery")
	out = append(out, protoString(2, sceneryVersion)...)
	return out
}

func protoKeyValue(key string, value any) []byte {
	out := protoString(1, key)
	out = append(out, protoMessage(2, protoAnyValue(value))...)
	return out
}

func protoAnyValue(value any) []byte {
	switch v := value.(type) {
	case bool:
		return protoVarint(2, boolVarint(v))
	case int:
		return protoVarint(3, uint64(v))
	case int64:
		return protoVarint(3, uint64(v))
	case uint64:
		return protoVarint(3, v)
	case float64:
		return protoDouble(4, v)
	case string:
		return protoString(1, v)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return protoString(1, "")
		}
		return protoString(1, string(data))
	}
}

func logSeverityNumber(level string) uint64 {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "trace":
		return 1
	case "debug":
		return 5
	case "info":
		return 9
	case "warn", "warning":
		return 13
	case "error":
		return 17
	case "fatal":
		return 21
	default:
		return 0
	}
}

func boolVarint(value bool) uint64 {
	if value {
		return 1
	}
	return 0
}

func mustHexBytes(value string) []byte {
	if value == "" {
		return nil
	}
	data, err := hex.DecodeString(value)
	if err != nil {
		return nil
	}
	return data
}

func protoMessage(field int, msg []byte) []byte {
	out := protoKey(field, 2)
	out = append(out, protoRawVarint(uint64(len(msg)))...)
	return append(out, msg...)
}

func protoString(field int, value string) []byte {
	return protoBytes(field, []byte(value))
}

func protoBytes(field int, value []byte) []byte {
	out := protoKey(field, 2)
	out = append(out, protoRawVarint(uint64(len(value)))...)
	return append(out, value...)
}

func protoVarint(field int, value uint64) []byte {
	out := protoKey(field, 0)
	return append(out, protoRawVarint(value)...)
}

func protoFixed64(field int, value uint64) []byte {
	out := protoKey(field, 1)
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], value)
	return append(out, buf[:]...)
}

func protoDouble(field int, value float64) []byte {
	return protoFixed64(field, math.Float64bits(value))
}

func protoKey(field int, kind uint64) []byte {
	return protoRawVarint(uint64(field)<<3 | kind)
}

func protoRawVarint(value uint64) []byte {
	var out []byte
	for value >= 0x80 {
		out = append(out, byte(value)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}

func traceOTLPKind(kind string) uint64 {
	switch kind {
	case "HTTP", "DB", "STORAGE", "EGRESS":
		return 3
	case "PUBLISH":
		return 4
	case "EVENT", "DURABLE":
		return 5
	case "INTERNAL", "WORK", "AUTH", "WORKER_START":
		return 1
	default:
		return 2
	}
}
