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
// client's own on the resource, the scope, the span and its event, none of
// which may arrive.
func clockTraces(marker string, d deviceTimes) ptraceotlp.ExportRequest {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "integration")
	rs.Resource().Attributes().PutStr(harness.MarkerKey, marker)
	rs.Resource().Attributes().PutInt(offsetAttribute, 1)
	ss := rs.ScopeSpans().AppendEmpty()
	ss.Scope().Attributes().PutInt(offsetAttribute, 1)
	span := ss.Spans().AppendEmpty()
	span.SetName("skewed")
	span.SetTraceID(pcommon.TraceID{7, 7, 7})
	span.SetSpanID(pcommon.SpanID{7, 7})
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(d.start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(d.end))
	span.Attributes().PutStr(offsetAttribute, "forged")
	event := span.Events().AppendEmpty()
	event.SetName("inside")
	event.SetTimestamp(pcommon.NewTimestampFromTime(d.event))
	event.Attributes().PutInt(offsetAttribute, 1)
	return ptraceotlp.NewExportRequestFromTraces(td)
}

// clockLogs is one record at d's times, forging clock.offset_ms as
// clockTraces does.
func clockLogs(marker string, d deviceTimes) plogotlp.ExportRequest {
	ld := plog.NewLogs()
	rl := ld.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", "integration")
	rl.Resource().Attributes().PutStr(harness.MarkerKey, marker)
	rl.Resource().Attributes().PutInt(offsetAttribute, 1)
	sl := rl.ScopeLogs().AppendEmpty()
	sl.Scope().Attributes().PutInt(offsetAttribute, 1)
	lr := sl.LogRecords().AppendEmpty()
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
	// Above the span and record, and on the event, the key is never the
	// collector's: whatever is there is the client's forgery.
	for level, attrs := range map[string]pcommon.Map{
		"the traces resource": td.ResourceSpans().At(0).Resource().Attributes(),
		"the traces scope":    td.ResourceSpans().At(0).ScopeSpans().At(0).Scope().Attributes(),
		"the span event":      span.Events().At(0).Attributes(),
		"the logs resource":   ld.ResourceLogs().At(0).Resource().Attributes(),
		"the logs scope":      ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().Attributes(),
	} {
		_, forged := attrs.Get(offsetAttribute)
		assert.False(t, forged, "the client's %s arrived on %s: %v", offsetAttribute, level, attrs.AsRaw())
	}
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

	t.Run("many items", manyScenarios(env, sink))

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

// A request of several resources, scopes and items: the first resource holds
// two scopes, the first of them a parent and its child, so every level has a
// second member a correction could miss. Each item is named for where it
// sits and stamped a different time; each forges clock.offset_ms.
var manyItems = []struct {
	name            string
	resource, scope int
	// startsBefore and lasts place the item by the device's clock.
	startsBefore, lasts time.Duration
}{
	{name: "parent", resource: 0, scope: 0, startsBefore: 4 * time.Second, lasts: 3 * time.Second},
	{name: "child", resource: 0, scope: 0, startsBefore: 3500 * time.Millisecond, lasts: time.Second},
	{name: "second scope", resource: 0, scope: 1, startsBefore: 2 * time.Second, lasts: 500 * time.Millisecond},
	{name: "second resource", resource: 1, scope: 0, startsBefore: time.Second, lasts: 250 * time.Millisecond},
}

// itemTimes is one item's start and end; a record's time and observed time.
type itemTimes struct{ start, end time.Time }

// manyRequests builds manyItems as one traces request and one logs request
// stamped by a device whose clock reads deviceNow, and returns what each
// item was stamped.
func manyRequests(marker string, deviceNow time.Time) (ptraceotlp.ExportRequest, plogotlp.ExportRequest, map[string]itemTimes) {
	td, ld := ptrace.NewTraces(), plog.NewLogs()
	sent := map[string]itemTimes{}
	for i, it := range manyItems {
		for td.ResourceSpans().Len() <= it.resource {
			for _, r := range []pcommon.Resource{td.ResourceSpans().AppendEmpty().Resource(), ld.ResourceLogs().AppendEmpty().Resource()} {
				r.Attributes().PutStr("service.name", "integration")
				r.Attributes().PutStr(harness.MarkerKey, marker)
				r.Attributes().PutInt(offsetAttribute, 1)
			}
		}
		rs, rl := td.ResourceSpans().At(it.resource), ld.ResourceLogs().At(it.resource)
		for rs.ScopeSpans().Len() <= it.scope {
			rs.ScopeSpans().AppendEmpty().Scope().Attributes().PutInt(offsetAttribute, 1)
			rl.ScopeLogs().AppendEmpty().Scope().Attributes().PutInt(offsetAttribute, 1)
		}
		times := itemTimes{start: deviceNow.Add(-it.startsBefore), end: deviceNow.Add(-it.startsBefore + it.lasts)}
		sent[it.name] = times

		span := rs.ScopeSpans().At(it.scope).Spans().AppendEmpty()
		span.SetName(it.name)
		span.SetTraceID(pcommon.TraceID{8, 8, 8})
		span.SetSpanID(pcommon.SpanID{8, byte(i + 1)})
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(times.start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(times.end))
		span.Attributes().PutInt(offsetAttribute, 1)

		lr := rl.ScopeLogs().At(it.scope).LogRecords().AppendEmpty()
		lr.Body().SetStr(it.name)
		lr.SetTimestamp(pcommon.NewTimestampFromTime(times.start))
		lr.SetObservedTimestamp(pcommon.NewTimestampFromTime(times.end))
		lr.Attributes().PutInt(offsetAttribute, 1)
	}
	return ptraceotlp.NewExportRequestFromTraces(td), plogotlp.NewExportRequestFromLogs(ld), sent
}

// manyArrival is one item of manyItems as the sink received it.
type manyArrival struct {
	itemTimes
	attrs pcommon.Map
}

// manyArrived collects every span and record under marker, by name, and
// fails on a client's clock.offset_ms at any resource or scope.
func manyArrived(t *testing.T, sink *harness.Sink, marker string) (spans, records map[string]manyArrival) {
	t.Helper()
	unforged := func(level string, attrs pcommon.Map) {
		_, forged := attrs.Get(offsetAttribute)
		assert.False(t, forged, "the client's %s arrived on %s: %v", offsetAttribute, level, attrs.AsRaw())
	}
	marked := func(r pcommon.Resource) bool {
		v, ok := r.Attributes().Get(harness.MarkerKey)
		return ok && v.Str() == marker
	}
	collect := func() {
		spans, records = map[string]manyArrival{}, map[string]manyArrival{}
		r := sink.Received()
		for _, td := range r.Traces {
			for _, rs := range td.ResourceSpans().All() {
				if !marked(rs.Resource()) {
					continue
				}
				for _, ss := range rs.ScopeSpans().All() {
					for _, span := range ss.Spans().All() {
						spans[span.Name()] = manyArrival{
							itemTimes: itemTimes{start: span.StartTimestamp().AsTime(), end: span.EndTimestamp().AsTime()},
							attrs:     span.Attributes(),
						}
					}
				}
			}
		}
		for _, ld := range r.Logs {
			for _, rl := range ld.ResourceLogs().All() {
				if !marked(rl.Resource()) {
					continue
				}
				for _, sl := range rl.ScopeLogs().All() {
					for _, lr := range sl.LogRecords().All() {
						records[lr.Body().AsString()] = manyArrival{
							itemTimes: itemTimes{start: lr.Timestamp().AsTime(), end: lr.ObservedTimestamp().AsTime()},
							attrs:     lr.Attributes(),
						}
					}
				}
			}
		}
	}
	require.Eventually(t, func() bool {
		collect()
		return len(spans) == len(manyItems) && len(records) == len(manyItems)
	}, eventually, 10*time.Millisecond, "%s: not every span and record arrived", marker)

	r := sink.Received()
	for _, td := range r.Traces {
		for _, rs := range td.ResourceSpans().All() {
			if marked(rs.Resource()) {
				unforged("a traces resource", rs.Resource().Attributes())
				for _, ss := range rs.ScopeSpans().All() {
					unforged("a traces scope", ss.Scope().Attributes())
				}
			}
		}
	}
	for _, ld := range r.Logs {
		for _, rl := range ld.ResourceLogs().All() {
			if marked(rl.Resource()) {
				unforged("a logs resource", rl.Resource().Attributes())
				for _, sl := range rl.ScopeLogs().All() {
					unforged("a logs scope", sl.Scope().Attributes())
				}
			}
		}
	}
	return spans, records
}

// manyScenarios sends manyItems once corrected and once with no header, over
// each protocol: a request moves as one, by one offset, or not at all.
func manyScenarios(env shipped, sink *harness.Sink) func(*testing.T) {
	return func(t *testing.T) {
		const skew = -10 * time.Minute
		for _, p := range protocols {
			t.Run("corrected/"+p.String(), func(t *testing.T) {
				marker := "clock/many/corrected/" + p.String()
				before := time.Now()
				deviceNow := before.Add(skew)
				traces, logs, sent := manyRequests(marker, deviceNow)
				cl := env.clients.withHeader(clientTimeHeader, nanos(deviceNow)...)
				got := cl.export(t.Context(), t, p, harness.SignalTraces, traces)
				require.Equal(t, codes.OK, got.code, got.message)
				got = cl.export(t.Context(), t, p, harness.SignalLogs, logs)
				require.Equal(t, codes.OK, got.code, got.message)
				after := time.Now()

				spans, records := manyArrived(t, sink, marker)
				for kind, arrived := range map[string]map[string]manyArrival{"span": spans, "record": records} {
					// One request, one offset: every item moved exactly as
					// far as the first.
					shift := arrived["parent"].start.Sub(sent["parent"].start)
					assert.GreaterOrEqual(t, shift, -skew, "the %ss were shifted %v, less than the device's skew", kind, shift)
					assert.LessOrEqual(t, shift, -skew+after.Sub(before), "the %ss were shifted %v, beyond the skew and the transit", kind, shift)
					for name, was := range sent {
						now := arrived[name]
						assert.Equal(t, shift, now.start.Sub(was.start), "%s %q: its first time moved by another offset", kind, name)
						assert.Equal(t, shift, now.end.Sub(was.end), "%s %q: its second time moved by another offset", kind, name)
						offset, ok := now.attrs.Get(offsetAttribute)
						require.True(t, ok, "%s %q carries no %s", kind, name, offsetAttribute)
						assert.Equal(t, shift.Milliseconds(), offset.Int(), "%s %q: %s", kind, name, offsetAttribute)
					}
					assert.Equal(t, sent["child"].start.Sub(sent["parent"].start), arrived["child"].start.Sub(arrived["parent"].start),
						"the child %s starts as long after its parent as it was sent", kind)
				}
			})

			t.Run("untouched/"+p.String(), func(t *testing.T) {
				marker := "clock/many/untouched/" + p.String()
				traces, logs, sent := manyRequests(marker, time.Now())
				got := env.clients.export(t.Context(), t, p, harness.SignalTraces, traces)
				require.Equal(t, codes.OK, got.code, got.message)
				got = env.clients.export(t.Context(), t, p, harness.SignalLogs, logs)
				require.Equal(t, codes.OK, got.code, got.message)

				spans, records := manyArrived(t, sink, marker)
				for kind, arrived := range map[string]map[string]manyArrival{"span": spans, "record": records} {
					for name, was := range sent {
						now := arrived[name]
						assert.Equal(t, was.start.UnixNano(), now.start.UnixNano(), "%s %q: its first time was moved", kind, name)
						assert.Equal(t, was.end.UnixNano(), now.end.UnixNano(), "%s %q: its second time was moved", kind, name)
						_, forged := now.attrs.Get(offsetAttribute)
						assert.False(t, forged, "uncorrected %s %q carries %s: %v", kind, name, offsetAttribute, now.attrs.AsRaw())
					}
				}
			})
		}
	}
}

// TestClientClockOff switches the correction off with
// MAX_CLIENT_CLOCK_OFFSET=0s: a stated time, however close, is ignored, and
// the request counted out_of_bounds, there being no outcome of its own.
func TestClientClockOff(t *testing.T) {
	t.Parallel()
	sink := harness.NewSink(t)
	env := startShippedWith(t, sink, map[string]string{"MAX_CLIENT_CLOCK_OFFSET": "0s"}, nil)
	for _, p := range protocols {
		for name, stated := range map[string]time.Duration{"10 minutes behind": -10 * time.Minute, "the collector's own time": 0} {
			t.Run(name+"/"+p.String(), func(t *testing.T) {
				marker := "clock/off/" + name + "/" + p.String()
				beforeTraces, beforeLogs := clockCounts(t, env, "out_of_bounds")
				now := time.Now()
				sent := exportSkewed(t, env.clients, p, marker, now, nanos(now.Add(stated)))
				assertUntouched(t, sent, awaitClockArrival(t, sink, marker))
				awaitClockCounted(t, env, "out_of_bounds", beforeTraces, beforeLogs)
			})
		}
	}
	correctedTraces, correctedLogs := clockCounts(t, env, "corrected")
	assert.Zero(t, correctedTraces, "a switched-off correction counted a traces request as corrected")
	assert.Zero(t, correctedLogs, "a switched-off correction counted a logs request as corrected")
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
