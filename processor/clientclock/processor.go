package clientclock

import (
	"context"
	"math"
	"strconv"
	"time"

	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Header is the request header in which a client states its current time, as
// Unix nanoseconds in decimal, set afresh on every attempt. Over gRPC it is
// the metadata key of the same name.
const Header = "x-client-time"

// OffsetAttribute is the span and log record attribute that records the
// shift applied, in milliseconds: positive when the client's clock was
// behind the collector's. It is the collector's alone: a value the client
// sent under it is removed, from the resource, the scope, the span or record
// and a span's events, whether or not the request is corrected.
const OffsetAttribute = "clock.offset_ms"

// corrector shifts the timestamps of one request by the offset between the
// client's stated time and the collector's.
type corrector struct {
	maxOffset time.Duration
	now       func() time.Time
	requests  metric.Int64Counter
}

// offset is how far the collector's clock is ahead of the client's for the
// request in ctx, and what to do with it. The offset is meaningful only for
// outcomeCorrected. The estimate is one-way: it includes the time the
// request spent in transit, so it shifts slightly late, never early.
func (c *corrector) offset(ctx context.Context) (time.Duration, outcome) {
	values := client.FromContext(ctx).Metadata.Get(Header)
	if len(values) == 0 {
		return 0, outcomeNoHeader
	}
	if len(values) != 1 {
		return 0, outcomeInvalidHeader
	}
	clientNanos, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil || clientNanos <= 0 {
		return 0, outcomeInvalidHeader
	}
	// Both operands are positive int64s, so the difference cannot overflow.
	offset := time.Duration(c.now().UnixNano() - clientNanos)
	// A zero bound corrects nothing, not even a clock that agrees to the
	// nanosecond: the request is counted as beyond it.
	if c.maxOffset == 0 || offset.Abs() > c.maxOffset {
		return 0, outcomeOutOfBounds
	}
	return offset, outcomeCorrected
}

func (c *corrector) count(ctx context.Context, s signal, o outcome) {
	c.requests.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
		attribute.String("signal", s.String()),
		attribute.String("outcome", o.String()),
	)))
}

// processTraces shifts every span's start, end and event times by the
// request's offset and records it on the span. One offset is read per
// request, so spans keep their durations and their order.
func (c *corrector) processTraces(ctx context.Context, td ptrace.Traces) (ptrace.Traces, error) {
	offset, o := c.offset(ctx)
	c.count(ctx, signalTraces, o)
	for _, rs := range td.ResourceSpans().All() {
		rs.Resource().Attributes().Remove(OffsetAttribute)
		for _, ss := range rs.ScopeSpans().All() {
			ss.Scope().Attributes().Remove(OffsetAttribute)
			for _, span := range ss.Spans().All() {
				for _, event := range span.Events().All() {
					event.Attributes().Remove(OffsetAttribute)
					if o == outcomeCorrected {
						event.SetTimestamp(shift(event.Timestamp(), offset))
					}
				}
				if o != outcomeCorrected {
					span.Attributes().Remove(OffsetAttribute)
					continue
				}
				span.SetStartTimestamp(shift(span.StartTimestamp(), offset))
				span.SetEndTimestamp(shift(span.EndTimestamp(), offset))
				span.Attributes().PutInt(OffsetAttribute, offset.Milliseconds())
			}
		}
	}
	return td, nil
}

// processLogs shifts every record's time and observed time by the request's
// offset and records it on the record.
func (c *corrector) processLogs(ctx context.Context, ld plog.Logs) (plog.Logs, error) {
	offset, o := c.offset(ctx)
	c.count(ctx, signalLogs, o)
	for _, rl := range ld.ResourceLogs().All() {
		rl.Resource().Attributes().Remove(OffsetAttribute)
		for _, sl := range rl.ScopeLogs().All() {
			sl.Scope().Attributes().Remove(OffsetAttribute)
			for _, record := range sl.LogRecords().All() {
				if o != outcomeCorrected {
					record.Attributes().Remove(OffsetAttribute)
					continue
				}
				record.SetTimestamp(shift(record.Timestamp(), offset))
				record.SetObservedTimestamp(shift(record.ObservedTimestamp(), offset))
				record.Attributes().PutInt(OffsetAttribute, offset.Milliseconds())
			}
		}
	}
	return ld, nil
}

// shift is ts moved by offset. Zero means "not set" in OTLP and stays zero;
// a result outside what a timestamp can hold stops at its nearest end, and
// never at zero, so a shifted time is never mistaken for an absent one.
func shift(ts pcommon.Timestamp, offset time.Duration) pcommon.Timestamp {
	if ts == 0 {
		return 0
	}
	const latest = pcommon.Timestamp(math.MaxInt64)
	if offset < 0 {
		back := pcommon.Timestamp(-offset) // #nosec G115 -- negated negative, so positive
		if back >= ts {
			return 1
		}
		return ts - back
	}
	forward := pcommon.Timestamp(offset) // #nosec G115 -- not negative here
	if ts > latest || forward > latest-ts {
		return latest
	}
	return ts + forward
}
