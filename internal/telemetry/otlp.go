package telemetry

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// This file is a small OTLP/HTTP trace exporter. The official
// otlptracehttp exporter links google.golang.org/grpc into the binary (its
// shared option struct imports it, and so does the proto collector package),
// which adds several megabytes for a transport Ether never uses. Here the
// spans are converted with the OTLP proto types and POSTed as
// application/x-protobuf. The collector request message is a repeated
// ResourceSpans at field 1, so it is written by hand with protowire to keep
// the grpc-bearing collector package out of the build.

const (
	defaultOTLPEndpoint = "http://localhost:4318"
	defaultOTLPTimeout  = 10 * time.Second
	tracesPath          = "/v1/traces"
	// Field 1 of ExportTraceServiceRequest is `repeated ResourceSpans resource_spans`.
	exportRequestResourceSpansField = protowire.Number(1)
)

// spanExporter implements sdktrace.SpanExporter over OTLP/HTTP protobuf.
type spanExporter struct {
	endpoint string
	headers  map[string]string
	timeout  time.Duration
	client   *http.Client
}

// newSpanExporter reads the standard OTEL_EXPORTER_OTLP_* variables:
// TRACES_ENDPOINT wins over ENDPOINT (plus /v1/traces); TRACES_HEADERS wins
// over HEADERS; TIMEOUT is in milliseconds.
func newSpanExporter() *spanExporter {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	if endpoint == "" {
		base := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
		if base == "" {
			base = defaultOTLPEndpoint
		}
		endpoint = strings.TrimSuffix(base, "/") + tracesPath
	}
	headers := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS")
	if headers == "" {
		headers = os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")
	}
	timeout := defaultOTLPTimeout
	if ms, err := strconv.Atoi(os.Getenv("OTEL_EXPORTER_OTLP_TIMEOUT")); err == nil && ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	return &spanExporter{
		endpoint: endpoint,
		headers:  parseHeaders(headers),
		timeout:  timeout,
		client:   &http.Client{Timeout: timeout},
	}
}

// parseHeaders reads "k1=v1,k2=v2" with percent-encoded values, as the OTLP spec says.
func parseHeaders(s string) map[string]string {
	h := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			continue
		}
		if dec, err := url.QueryUnescape(strings.TrimSpace(v)); err == nil {
			v = dec
		}
		h[k] = v
	}
	return h
}

// ExportSpans sends one batch of ended spans.
func (e *spanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if len(spans) == 0 {
		return nil
	}
	body := encodeExportRequest(buildResourceSpans(spans))
	return e.post(ctx, body)
}

// Shutdown releases idle connections. Spans are flushed by the batcher before this runs.
func (e *spanExporter) Shutdown(context.Context) error {
	e.client.CloseIdleConnections()
	return nil
}

func (e *spanExporter) post(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("otlp traces request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	for k, v := range e.headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("otlp traces export: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("otlp traces export: HTTP %s", resp.Status)
	}
	return nil
}

// encodeExportRequest writes ExportTraceServiceRequest{resource_spans} by hand.
func encodeExportRequest(rss []*tracepb.ResourceSpans) []byte {
	var b []byte
	for _, rs := range rss {
		raw, err := proto.Marshal(rs)
		if err != nil {
			continue
		}
		b = protowire.AppendTag(b, exportRequestResourceSpansField, protowire.BytesType)
		b = protowire.AppendBytes(b, raw)
	}
	return b
}

// scopeKey groups spans under one ResourceSpans by instrumentation scope.
type scopeKey struct {
	rs                    *tracepb.ResourceSpans
	name, version, schema string
}

// buildResourceSpans groups spans by resource and instrumentation scope.
func buildResourceSpans(spans []sdktrace.ReadOnlySpan) []*tracepb.ResourceSpans {
	var out []*tracepb.ResourceSpans
	byRes := map[*resource.Resource]*tracepb.ResourceSpans{}
	byScope := map[scopeKey]*tracepb.ScopeSpans{}
	for _, s := range spans {
		res := s.Resource()
		rs := byRes[res]
		if rs == nil {
			rs = &tracepb.ResourceSpans{
				Resource:  &resourcepb.Resource{Attributes: toKeyValues(res.Attributes())},
				SchemaUrl: res.SchemaURL(),
			}
			byRes[res] = rs
			out = append(out, rs)
		}
		sc := s.InstrumentationScope()
		key := scopeKey{rs: rs, name: sc.Name, version: sc.Version, schema: sc.SchemaURL}
		ss := byScope[key]
		if ss == nil {
			ss = &tracepb.ScopeSpans{
				Scope:     &commonpb.InstrumentationScope{Name: sc.Name, Version: sc.Version},
				SchemaUrl: sc.SchemaURL,
			}
			byScope[key] = ss
			rs.ScopeSpans = append(rs.ScopeSpans, ss)
		}
		ss.Spans = append(ss.Spans, toSpan(s))
	}
	return out
}

func toSpan(s sdktrace.ReadOnlySpan) *tracepb.Span {
	sc := s.SpanContext()
	tid := sc.TraceID()
	sid := sc.SpanID()
	// Bits 8 and 9 (SPAN_FLAGS_CONTEXT_HAS_IS_REMOTE, _IS_REMOTE) describe the parent.
	flags := uint32(sc.TraceFlags()) | 0x100
	if s.Parent().IsRemote() {
		flags |= 0x200
	}
	sp := &tracepb.Span{
		TraceId:                tid[:],
		SpanId:                 sid[:],
		TraceState:             sc.TraceState().String(),
		Flags:                  flags,
		Name:                   s.Name(),
		Kind:                   tracepb.Span_SpanKind(s.SpanKind()),
		StartTimeUnixNano:      uint64(s.StartTime().UnixNano()),
		EndTimeUnixNano:        uint64(s.EndTime().UnixNano()),
		Attributes:             toKeyValues(s.Attributes()),
		DroppedAttributesCount: uint32(s.DroppedAttributes()),
		DroppedEventsCount:     uint32(s.DroppedEvents()),
		DroppedLinksCount:      uint32(s.DroppedLinks()),
		Status:                 toStatus(s.Status().Code, s.Status().Description),
	}
	if parent := s.Parent(); parent.IsValid() {
		pid := parent.SpanID()
		sp.ParentSpanId = pid[:]
	}
	for _, ev := range s.Events() {
		sp.Events = append(sp.Events, &tracepb.Span_Event{
			TimeUnixNano:           uint64(ev.Time.UnixNano()),
			Name:                   ev.Name,
			Attributes:             toKeyValues(ev.Attributes),
			DroppedAttributesCount: uint32(ev.DroppedAttributeCount),
		})
	}
	for _, l := range s.Links() {
		ltid := l.SpanContext.TraceID()
		lsid := l.SpanContext.SpanID()
		sp.Links = append(sp.Links, &tracepb.Span_Link{
			TraceId:                ltid[:],
			SpanId:                 lsid[:],
			TraceState:             l.SpanContext.TraceState().String(),
			Attributes:             toKeyValues(l.Attributes),
			DroppedAttributesCount: uint32(l.DroppedAttributeCount),
		})
	}
	return sp
}

func toStatus(c codes.Code, desc string) *tracepb.Status {
	st := &tracepb.Status{Message: desc}
	switch c {
	case codes.Ok:
		st.Code = tracepb.Status_STATUS_CODE_OK
	case codes.Error:
		st.Code = tracepb.Status_STATUS_CODE_ERROR
	default:
		st.Code = tracepb.Status_STATUS_CODE_UNSET
	}
	return st
}

func toKeyValues(attrs []attribute.KeyValue) []*commonpb.KeyValue {
	if len(attrs) == 0 {
		return nil
	}
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for _, kv := range attrs {
		out = append(out, &commonpb.KeyValue{Key: string(kv.Key), Value: toAnyValue(kv.Value)})
	}
	return out
}

func toAnyValue(v attribute.Value) *commonpb.AnyValue {
	switch v.Type() {
	case attribute.BOOL:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v.AsBool()}}
	case attribute.INT64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v.AsInt64()}}
	case attribute.FLOAT64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v.AsFloat64()}}
	case attribute.STRING:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v.AsString()}}
	case attribute.BOOLSLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsBoolSlice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: x}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	case attribute.INT64SLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsInt64Slice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: x}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	case attribute.FLOAT64SLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsFloat64Slice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: x}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	case attribute.STRINGSLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsStringSlice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: x}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	}
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v.String()}}
}
