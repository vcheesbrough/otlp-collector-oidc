# 0002 — The client's clock is corrected by a small custom processor

**Status:** accepted, 2026-12-12 (iteration 20, card #698).

## Decision

A third custom component, the `clientclock` processor, corrects the timestamps of a
request whose sender states its own time in an `x-client-time` header. It sits first
in the traces and logs chains, after `memory_limiter` and before the payload bounds.
The receiver sets `include_metadata`, the stock mechanism by which request headers
reach a processor.

A stated time further than `MAX_CLIENT_CLOCK_OFFSET` (default `168h`) from the
collector's clock is **ignored**, not clamped, and counted.

## The question

Card #698 left open whether the image could read a request header and shift
timestamps with its current pipeline, or needed custom code. Three ways were weighed.

**Stock processors only.** `attributes` can copy a header onto every span and record
(`from_context: metadata.x-client-time`, with `include_metadata` on the receiver),
and OTTL in `transform` can do the arithmetic: `Unix(0, Int(…))`, `Now()`, time minus
time, time plus duration all exist on the pinned release. The shift itself is
therefore possible with no Go. It was rejected on what it cannot do:

- **It cannot count.** The card asks for corrected, missing and out-of-bounds
  requests to be counted, and the repository's rule is that every refusal names its
  reason and is counted. Neither processor emits a counter by outcome; the only stock
  route to one is a connector feeding a metrics pipeline, which would put the
  product's own telemetry among the client's, not on `:8888`.
- **It cannot tell a malformed header from a missing one.** OTTL under
  `error_mode: ignore` skips the statement either way.
- **It has no single receive time.** Each OTTL statement reads its own `Now()`, per
  span, so a span's start and end, and two spans of one request, would be shifted by
  slightly different amounts; keeping one offset means stashing it in a temporary
  attribute per item and deleting it afterwards.
- **The rule would live in OTTL strings** spread over two processors, with the audit
  attribute's unit conversion and the bound's two-sided comparison among them, tested
  only end to end.

**In the receiver.** `otlpsingleport` is ours, sees the header directly and knows the
receive time exactly. Rejected: the receiver's job is the listener and dispatch
(DESIGN §4.1), it is deliberately replaceable by the stock receiver should upstream
grow a shared listener, and a mounted pipeline could neither move nor drop a
correction buried in it.

**A custom processor** — chosen. About a hundred lines of production Go: one
function reads the header and decides, one shifts spans, one shifts records. It
counts through its generated `TelemetryBuilder` with a closed outcome set, takes its
clock by injection, and is one line of a pipeline, so a mounted configuration can
place or omit it. The cost is a third component to carry across collector upgrades;
it uses only `client`, `pdata` and `processorhelper`, the stablest surfaces there are.

## Ignore beyond the bound, not clamp

Clamping the offset to the bound would shift a badly wrong device's data by the bound
and leave it both wrong and labelled with a `clock.offset_ms` that is not the real
difference. Ignoring leaves the timestamps the client's own, which the payload bounds
then judge as they always have. In practice an out-of-bounds header is a unit
mistake — milliseconds or seconds for nanoseconds puts the stated time decades away —
and that should be visible as its own count, not half-corrected.

## What the bound is for

The header gives a client no power it lacked. Uncorrected, a client can already
stamp its data anywhere between `MAX_PAST_AGE` ago and `MAX_FUTURE_SKEW` ahead; the
correction runs before those bounds, so corrected data is confined to exactly the
same window. The bound on the offset is therefore a sanity limit, not the trust
boundary, and its default can be generous: `168h`, above the default `MAX_PAST_AGE`
of `48h`, because a device slow enough to have its data dropped as too old is the
case the correction exists for. `0s` turns the correction off; a request carrying
the header is then counted `out_of_bounds`, there being no fifth outcome for it.

## Consequences

- `clock.offset_ms` is the collector's attribute: whatever a client sends under it —
  on the resource, the scope, the span or record, or a span event — is removed,
  corrected or not, so the only record of a correction cannot be forged.
- The estimate is one-way. It includes the request's time in transit, so it shifts
  late by that much and never early; it cannot do the causality clamp a round-trip
  estimator on the client could. Tens of milliseconds, against the minutes it removes.
- The collector's own clock becomes the reference for client data. A wrong host clock
  moves every corrected client onto it.
- Metrics are not corrected: the card scopes spans and logs, and the metrics chain
  has no `clientclock`. A datapoint keeps the time its client gave it.
- `include_metadata` puts every request header, the bearer token among them, in the
  request's in-memory client metadata. Nothing in the shipped pipeline reads any key
  but `x-client-time`, no component logs it, and the exporters forward none of it.
- A browser on another origin must be allowed to send the header, so the rendered
  CORS policy lists `X-Client-Time`.
