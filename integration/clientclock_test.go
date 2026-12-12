package integration

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc/codes"

	"github.com/vcheesbrough/otlp-collector-oidc/integration/harness"
)

// The client's clock (DESIGN §5, "The client's clock"): a request stating its
// sender's time in x-client-time has every span and record timestamp shifted
// by the difference from the collector's clock, before the payload bounds
// judge it, and carries the shift as clock.offset_ms. Every request is
// counted by what was done with it.

const (
	clientTimeHeader = "x-client-time"
	offsetAttribute  = "clock.offset_ms"
	clockRequests    = "otelcol_clientclock_requests"
)

// clockEnv is the shape the correction runs in: bounds small enough that a
// scenario crosses each with hours, not days.
func clockEnv() map[string]string {
	return map[string]string{
		"MAX_PAST_AGE":            "1h",
		"MAX_FUTURE_SKEW":         "5m",
		"MAX_CLIENT_CLOCK_OFFSET": "3h",
		"ALLOWED_METRIC_NAMES":    `app\.requests`,
	}
}

// deviceTimes is what a device stamps on one span and one record, reading
// its own clock at now: a span of one second with an event inside it, and a
// record observed a little after it was written.
type deviceTimes struct {
	start, end, event time.Time
	logged, observed  time.Time
}

func deviceTimesAt(now time.Time) deviceTimes {
	return deviceTimes{
		start:    now.Add(-2 * time.Second),
		end:      now.Add(-time.Second),
		event:    now.Add(-1500 * time.Millisecond),
		logged:   now.Add(-time.Second),
		observed: now.Add(-900 * time.Millisecond),
	}
}

// clockTraces is one span at d's times. It carries a clock.offset_ms of the
// client's own, which must never arrive.
func clockTraces(marker string, d deviceTimes) ptraceotlp.ExportRequest {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "integration")
	rs.Resource().Attributes().PutStr(harness.MarkerKey, marker)
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName("skewed")
	span.SetTraceID(pcommon.TraceID{7, 7, 7})
	span.SetSpanID(pcommon.SpanID{7, 7})
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(d.start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(d.end))
	span.Attributes().PutStr(offsetAttribute, "forged")
	event := span.Events().AppendEmpty()
	event.SetName("inside")
	event.SetTimestamp(pcommon.NewTimestampFromTime(d.event))
	return ptraceotlp.NewExportRequestFromTraces(td)
}

// clockLogs is one record at d's times, forging clock.offset_ms as
// clockTraces does.
func clockLogs(marker string, d deviceTimes) plogotlp.ExportRequest {
	ld := plog.NewLogs()
	rl := ld.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", "integration")
	rl.Resource().Attributes().PutStr(harness.MarkerKey, marker)
	lr := rl.ScopeLogs().AppendEmpty().LogRecords().AppendEmpty()
	lr.Body().SetStr("skewed")
	lr.SetTimestamp(pcommon.NewTimestampFromTime(d.logged))
	lr.SetObservedTimestamp(pcommon.NewTimestampFromTime(d.observed))
	lr.Attributes().PutInt(offsetAttribute, 1)
	return plogotlp.NewExportRequestFromLogs(ld)
}

// clockArrival is marker's span and record as the sink received them.
type clockArrival struct {
	deviceTimes
	spanAttrs, logAttrs pcommon.Map
}

func awaitClockArrival(t *testing.T, sink *harness.Sink, marker string) clockArrival {
	t.Helper()
	var td ptrace.Traces
	var ld plog.Logs
	require.Eventually(t, func() bool {
		r := sink.Received()
		var okT, okL bool
		td, okT = harness.FindTraces(r.Traces, marker)
		ld, okL = harness.FindLogs(r.Logs, marker)
		return okT && okL
	}, eventually, 10*time.Millisecond, "%s never arrived as a span and a record", marker)
	span := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	lr := ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)
	require.Equal(t, 1, span.Events().Len(), "the span's event")
	return clockArrival{
		deviceTimes: deviceTimes{
			start:    span.StartTimestamp().AsTime(),
			end:      span.EndTimestamp().AsTime(),
			event:    span.Events().At(0).Timestamp().AsTime(),
			logged:   lr.Timestamp().AsTime(),
			observed: lr.ObservedTimestamp().AsTime(),
		},
		spanAttrs: span.Attributes(),
		logAttrs:  lr.Attributes(),
	}
}

// clockCounts reads the request counter for one outcome, by signal.
func clockCounts(t *testing.T, env shipped, outcome string) (traces, logs float64) {
	t.Helper()
	s := scrape(t, env.collector)
	return s.Sum(clockRequests, map[string]string{"outcome": outcome, "signal": "traces"}),
		s.Sum(clockRequests, map[string]string{"outcome": outcome, "signal": "logs"})
}

// awaitClockCounted waits for the counter of outcome to have moved by one
// request of each signal since the before values.
func awaitClockCounted(t *testing.T, env shipped, outcome string, beforeTraces, beforeLogs float64) {
	t.Helper()
	var traces, logs float64
	assert.Eventually(t, func() bool {
		traces, logs = clockCounts(t, env, outcome)
		return traces-beforeTraces == 1 && logs-beforeLogs == 1
	}, eventually, 50*time.Millisecond, "%s{outcome=%q} never moved by one request a signal", clockRequests, outcome)
}

// nanos is the header a correct client sends at now.
func nanos(now time.Time) []string {
	return []string{strconv.FormatInt(now.UnixNano(), 10)}
}

// exportSkewed sends one span and one record stamped by a device whose clock
// reads deviceNow, with header as its x-client-time values (none when nil),
// and returns what was sent.
func exportSkewed(t *testing.T, cl clients, p protocol, marker string, deviceNow time.Time, header []string) deviceTimes {
	t.Helper()
	if header != nil {
		cl = cl.withHeader(clientTimeHeader, header...)
	}
	sent := deviceTimesAt(deviceNow)
	got := cl.export(t.Context(), t, p, harness.SignalTraces, clockTraces(marker, sent))
	require.Equal(t, codes.OK, got.code, got.message)
	got = cl.export(t.Context(), t, p, harness.SignalLogs, clockLogs(marker, sent))
	require.Equal(t, codes.OK, got.code, got.message)
	return sent
}

// assertCorrected checks got is sent shifted onto the collector's clock for
// a device whose clock is skew from the real one (negative: behind), sent
// between before and after: one shift per request, between -skew and -skew
// plus the time the exchange took, applied to every timestamp alike and
// recorded in milliseconds.
func assertCorrected(t *testing.T, sent deviceTimes, got clockArrival, skew time.Duration, before, after time.Time) {
	t.Helper()
	least, most := -skew, -skew+after.Sub(before)

	spanShift := got.start.Sub(sent.start)
	assert.GreaterOrEqual(t, spanShift, least, "the span was shifted %v, less than the device's skew", spanShift)
	assert.LessOrEqual(t, spanShift, most, "the span was shifted %v, beyond the device's skew and the transit", spanShift)
	assert.Equal(t, spanShift, got.end.Sub(sent.end), "the end moved with the start, so the duration holds")
	assert.Equal(t, spanShift, got.event.Sub(sent.event), "the event moved with its span")
	offset, ok := got.spanAttrs.Get(offsetAttribute)
	require.True(t, ok, "the span carries no %s: %v", offsetAttribute, got.spanAttrs.AsRaw())
	assert.Equal(t, pcommon.ValueTypeInt, offset.Type(), "the client's forged %s survived", offsetAttribute)
	assert.Equal(t, spanShift.Milliseconds(), offset.Int(), "%s on the span", offsetAttribute)

	logShift := got.logged.Sub(sent.logged)
	assert.GreaterOrEqual(t, logShift, least, "the record was shifted %v, less than the device's skew", logShift)
	assert.LessOrEqual(t, logShift, most, "the record was shifted %v, beyond the device's skew and the transit", logShift)
	assert.Equal(t, logShift, got.observed.Sub(sent.observed), "the observed time moved with the record's")
	offset, ok = got.logAttrs.Get(offsetAttribute)
	require.True(t, ok, "the record carries no %s: %v", offsetAttribute, got.logAttrs.AsRaw())
	assert.Equal(t, logShift.Milliseconds(), offset.Int(), "%s on the record", offsetAttribute)
}

// assertUntouched checks got is exactly what was sent, less the client's own
// clock.offset_ms.
func assertUntouched(t *testing.T, sent deviceTimes, got clockArrival) {
	t.Helper()
	for name, pair := range map[string][2]time.Time{
		"start":    {sent.start, got.start},
		"end":      {sent.end, got.end},
		"event":    {sent.event, got.event},
		"log time": {sent.logged, got.logged},
		"observed": {sent.observed, got.observed},
	} {
		assert.Equal(t, pair[0].UnixNano(), pair[1].UnixNano(), "the %s was moved by %v", name, pair[1].Sub(pair[0]))
	}
	_, onSpan := got.spanAttrs.Get(offsetAttribute)
	_, onRecord := got.logAttrs.Get(offsetAttribute)
	assert.False(t, onSpan, "an uncorrected span carries %s: %v", offsetAttribute, got.spanAttrs.AsRaw())
	assert.False(t, onRecord, "an uncorrected record carries %s: %v", offsetAttribute, got.logAttrs.AsRaw())
}

func TestClientClock(t *testing.T) {
	t.Parallel()
	sink := harness.NewSink(t)
	env := startShippedWith(t, sink, clockEnv(), nil)

	// A device whose clock is wrong, saying so: everything lands on the
	// collector's clock.
	corrected := []struct {
		name string
		// skew is the device's clock less the real one.
		skew time.Duration
	}{
		{name: "10 minutes behind", skew: -10 * time.Minute},
		// Uncorrected, MAX_FUTURE_SKEW would set these to now and flatten
		// the span.
		{name: "10 minutes ahead", skew: 10 * time.Minute},
		// Uncorrected, MAX_PAST_AGE would drop these.
		{name: "older than MAX_PAST_AGE by the device's clock", skew: -2 * time.Hour},
		{name: "a correct clock", skew: 0},
	}
	for _, p := range protocols {
		for _, tc := range corrected {
			t.Run("corrected/"+tc.name+"/"+p.String(), func(t *testing.T) {
				marker := "clock/corrected/" + tc.name + "/" + p.String()
				beforeTraces, beforeLogs := clockCounts(t, env, "corrected")
				before := time.Now()
				sent := exportSkewed(t, env.clients, p, marker, before.Add(tc.skew), nanos(before.Add(tc.skew)))
				after := time.Now()
				got := awaitClockArrival(t, sink, marker)
				assertCorrected(t, sent, got, tc.skew, before, after)
				assert.WithinDuration(t, before, got.start, time.Minute, "the span lands in the collector's receive window")
				awaitClockCounted(t, env, "corrected", beforeTraces, beforeLogs)
			})
		}
	}

	// Requests whose timestamps are left as sent, each counted under its
	// reason. The items are stamped by a correct clock, so they pass the
	// bounds and what arrives can be compared with what was sent.
	untouched := []struct {
		name string
		// header builds the x-client-time values from the real now; nil
		// sends none.
		header  func(now time.Time) []string
		outcome string
	}{
		{name: "no header", outcome: "no_header"},
		{name: "not a number", header: func(time.Time) []string { return []string{"yesterday"} }, outcome: "invalid_header"},
		{name: "empty", header: func(time.Time) []string { return []string{""} }, outcome: "invalid_header"},
		{name: "a fraction", header: func(now time.Time) []string { return []string{nanos(now)[0] + ".5"} }, outcome: "invalid_header"},
		{name: "negative", header: func(now time.Time) []string { return []string{"-" + nanos(now)[0]} }, outcome: "invalid_header"},
		{name: "zero", header: func(time.Time) []string { return []string{"0"} }, outcome: "invalid_header"},
		{name: "beyond an int64", header: func(time.Time) []string { return []string{"99999999999999999999"} }, outcome: "invalid_header"},
		{name: "sent twice", header: func(now time.Time) []string { return append(nanos(now), nanos(now)...) }, outcome: "invalid_header"},
		{name: "4 hours behind", header: func(now time.Time) []string { return nanos(now.Add(-4 * time.Hour)) }, outcome: "out_of_bounds"},
		{name: "4 hours ahead", header: func(now time.Time) []string { return nanos(now.Add(4 * time.Hour)) }, outcome: "out_of_bounds"},
		// The likely client bug: Date.now() as it comes.
		{name: "milliseconds", header: func(now time.Time) []string { return []string{strconv.FormatInt(now.UnixMilli(), 10)} }, outcome: "out_of_bounds"},
	}
	for _, p := range protocols {
		for _, tc := range untouched {
			t.Run("untouched/"+tc.name+"/"+p.String(), func(t *testing.T) {
				marker := "clock/untouched/" + tc.name + "/" + p.String()
				beforeTraces, beforeLogs := clockCounts(t, env, tc.outcome)
				now := time.Now()
				var header []string
				if tc.header != nil {
					header = tc.header(now)
				}
				sent := exportSkewed(t, env.clients, p, marker, now, header)
				assertUntouched(t, sent, awaitClockArrival(t, sink, marker))
				awaitClockCounted(t, env, tc.outcome, beforeTraces, beforeLogs)
			})
		}
	}

	// The same slow device as "older than MAX_PAST_AGE" above, not saying
	// what its clock reads: its data is as old as it claims, and dropped.
	for _, p := range protocols {
		t.Run("slow and silent/"+p.String(), func(t *testing.T) {
			marker := "clock/silent/" + p.String()
			beforeTraces, beforeLogs := clockCounts(t, env, "no_header")
			exportSkewed(t, env.clients, p, marker, time.Now().Add(-2*time.Hour), nil)
			awaitClockCounted(t, env, "no_header", beforeTraces, beforeLogs)
			// A witness sent after it has crossed the pipeline, so the
			// silent device's data would have arrived by now.
			exportSkewed(t, env.clients, p, marker+"/witness", time.Now(), nil)
			awaitClockArrival(t, sink, marker+"/witness")
			absentAt(t, sink, marker)
		})
	}

	// Metrics are not corrected: the chain has no clientclock, so a
	// datapoint keeps its time and no metrics request is counted.
	for _, p := range protocols {
		t.Run("metrics/"+p.String(), func(t *testing.T) {
			service := "clock-metrics-" + p.String()
			now := time.Now()
			at := now.Add(-10 * time.Minute)
			sendMetrics(t, env.clients.withHeader(clientTimeHeader, nanos(at)...), p, metricsRequest(service, nil,
				metricSpec{name: "app.requests", kind: kindCumulativeSum, value: 1, start: at.Add(-time.Second), at: at}))
			got := awaitMetric(t, sink, service, "app.requests", 1)
			dp := got[0].metric.Sum().DataPoints().At(0)
			assert.Equal(t, at.UnixNano(), dp.Timestamp().AsTime().UnixNano(), "the datapoint's time was moved")
			assert.Zero(t, scrape(t, env.collector).Sum(clockRequests, map[string]string{"signal": "metrics"}))
		})
	}
}

// clientClockDefaults is the shipped shape's half of TestClientClock: with
// nothing set, a device three days behind, which MAX_PAST_AGE's 48h would
// drop, is corrected.
func clientClockDefaults(env shipped) func(*testing.T) {
	return func(t *testing.T) {
		t.Parallel()
		const skew = -72 * time.Hour
		for _, p := range protocols {
			marker := "clock/defaults/" + p.String()
			before := time.Now()
			sent := exportSkewed(t, env.clients, p, marker, before.Add(skew), nanos(before.Add(skew)))
			after := time.Now()
			assertCorrected(t, sent, awaitClockArrival(t, env.sink, marker), skew, before, after)
		}
	}
}
