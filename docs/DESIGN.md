# otlp-collector-oidc — design

> An OpenTelemetry Collector distribution that authenticates OTLP clients with OIDC.
> This document is the product's design: what it does, what it refuses to do, and why.
> How the project is run (repository, board, branches, releases) is not in here.

## 1. Purpose

Browsers and mobile apps cannot be trusted to say who they are, and a stock OTLP
collector cannot tell them apart. `otlp-collector-oidc` accepts OTLP from
user-facing clients, authenticates every request against **any OIDC provider**, stamps
the provider-attested identity and the deployment-declared attributes onto the
telemetry, corrects the client's clock, bounds what a client can cost, and forwards
plain OTLP to **any** downstream collector or backend.

It assumes nothing about the consumer's reverse proxy, identity provider,
configuration store or hosting. One image; environment variables; TLS on by default.

## 2. Decisions

| Decision | Choice |
| --- | --- |
| Shape | A custom OpenTelemetry Collector distribution built with `ocb`: stock processors and exporters plus **three custom components** in Go — an authenticator extension, a single-port OTLP receiver and a processor that corrects the client's clock (see [decisions/0002-client-clock-processor.md](decisions/0002-client-clock-processor.md)) |
| Language | Go (see [decisions/0001-go-collector-distribution.md](decisions/0001-go-collector-distribution.md)) |
| Signals | Traces, logs **and metrics**; metrics on a separate pipeline that never carries identity |
| Downstream | Any OTLP endpoint, gRPC or HTTP, TLS optional, configured with the standard `OTEL_EXPORTER_OTLP_*` variables |
| Listener | **One** TLS port serving OTLP/gRPC and OTLP/HTTP; a self-signed certificate is embedded so the image runs with nothing mounted |
| Authentication | OIDC only: a JWT access token as a bearer. No cookies, no anonymous access, no API keys, no shared secrets |
| Publishing | Multi-arch image on `ghcr.io/vcheesbrough/otlp-collector-oidc` |
| Licence | PolyForm Noncommercial 1.0.0 (see `LICENSE`, `LICENSE-TIER.md`) |

Two facts verified against collector source shape the contract. First, the
authenticator never chooses a status: `authInterceptor` (`config/confighttp/server.go`)
hands every `Authenticate` error to the receiver's error handler
(`confighttp.WithErrorHandler`) as **401** with the error text, or writes exactly that
itself when no handler is installed. The status is therefore the receiver's, and this
receiver keeps **401** for every refusal of a token — 403 is deliberately never used —
and overrides it for one error only, not-ready → **503** (§3.3). Second,
`max_request_body_size` bounds the **decompressed** body.

## 3. Architecture

```
any client ──► [ consumer's proxy, or TLS here ] ──► otlp-collector-oidc ──► any OTLP endpoint
 bearer JWT                                          ├ oidcclientauth   the authenticator extension
                                                     ├ otlpsingleport   ONE TLS port: gRPC + HTTP /v1/{traces,logs,metrics}
                                                     ├ traces/logs:  memory_limiter · clientclock · filter · transform · attributes(identity) · resource(identity)
                                                     ├ metrics:      memory_limiter · filter · transform · resource(static only) · delta_to_cumulative
                                                     ├ otlp exporter  (gRPC or HTTP, TLS or plaintext, queue → batch → retry)
                                                     └ its own logs ──► the same logs upstream, as OTLP; own metrics on :8888
```

### 3.1 TLS is always on, and the image works with nothing mounted

The image build generates a self-signed certificate (`openssl req -x509`, CN
`otlp-collector-oidc`, SANs `otlp-collector-oidc`, `localhost`, `127.0.0.1`) into
`/etc/otlp-collector-oidc/tls/`, and the listener uses it by default. There is no
plaintext listener. A deployer overrides it by mounting their own pair and setting
`TLS_CERT_FILE` / `TLS_KEY_FILE`.

The embedded certificate provides encryption in transit behind a proxy that
re-encrypts to the container. It carries no identity worth trusting — it is per build
and public — so anything facing users directly mounts a real certificate.

### 3.2 Two deployment modes

- **Behind a reverse proxy.** The proxy terminates the public TLS and forwards HTTPS
  to the container, accepting the self-signed certificate or the mounted one, and
  does the rate limiting. Traefik is the documented proxy
  (`docs/proxies/traefik.md`); any other proxy is the consumer's to configure against
  the generic contract stated on that page: forward to the one port over HTTPS,
  trusting the container's certificate; carry HTTP/2 to the backend so gRPC works;
  route both `/v1/…` and `/opentelemetry.proto.collector…` to it; strip any mount
  prefix from the HTTP paths and never from the gRPC ones; rate-limit by source IP.
- **Direct.** A real certificate mounted, the container reachable itself.

**The product does not rate-limit.** In both modes that is the edge's job, by source
IP. It is the one thing a direct deployment must supply itself.

### 3.3 Health means "this process works", never "my dependencies work"

The `health_check` extension listens on loopback plain HTTP (`127.0.0.1:13133`) and the
image `HEALTHCHECK` probes only that: process up, pipelines running. It does **not**
check the upstream OTLP endpoint. Docker's single probe means "restart me"; an
upstream outage would restart every instance in a loop and discard the in-memory
sending queue that exists to ride out exactly that outage. Upstream health is a metric
and an alert instead: `otelcol_exporter_send_failed_*` and `otelcol_exporter_queue_size`
on `:8888`.

For the same reason the authenticator does not crash-loop on OIDC discovery failure:
it starts, retries discovery in the background, answers **503** (retryable, so clients
back off rather than stop) until the JWKS is loaded, and counts it as `not_ready`.
The 503 is the receiver's doing, not the extension's: `Authenticate` returns a
distinguished not-ready error, the interceptor passes it to the receiver's error
handler as it does every other authenticator error, and that handler alone answers
503 with a `Retry-After` for this one error and writes every other status it is given
unchanged (§4.1). Over gRPC the handler answers with the gRPC status itself —
`Unavailable` and `Unauthenticated`, with the same text (§4.1, §10).

### 3.4 The product's own logs go upstream, as OTLP

The collector's internal telemetry (`service::telemetry::logs`) gets an OTLP log
exporter pointed where client logs go — the effective logs exporter configuration, so
a per-signal `OTEL_EXPORTER_OTLP_LOGS_*` override is honoured. Every line the process
writes, including the authenticator's rate-limited rejection warnings (with `reason`
as a structured field), arrives in the same store as the client telemetry, identified
as itself: `service.name` from `OTEL_SERVICE_NAME` (default `otlp-collector-oidc`),
`service.version` from the build, and whatever `OTEL_RESOURCE_ATTRIBUTES` adds.

`OTEL_*` describes this process; `CLIENT_RESOURCE_ATTRIBUTES` describes the data it
forwards. The export is asynchronous and best-effort — an unreachable upstream never
delays startup or a request — and stdout keeps its copy so `docker logs` works when
upstream is the thing that is down. Its own metrics stay a Prometheus pull; it emits
no traces of its own.

As built: the collector's telemetry SDK exports through a `batch` processor under
`service::telemetry::logs::processors`, rendered from the logs signal's resolved
upstream (§6.2): for gRPC a URL whose scheme carries the TLS decision, for HTTP the
full path, which the SDK uses as given. The SDK's exporter has its own bounded queue
and no retry, and it always verifies TLS, so `UPSTREAM_TLS_INSECURE_SKIP_VERIFY` with
own logs upstream is refused at startup. The run command's own lines, written before
the collector exists, go through an SDK built from the same processors and resource,
so they arrive identically. One `service.instance.id` is chosen per process and set on
both, and on `target_info` at `:8888`. A final flush that cannot reach the upstream at
shutdown is a warning, not a failed exit.

## 4. The three custom components

### 4.1 `otlpsingleport` — the receiver

Built only on public collector and `pdata` APIs; not a fork of the stock receiver.

- **One `confighttp.ServerConfig` → one TLS listener.** It already advertises `h2`
  and `http/1.1` through ALPN (`confighttp/server.go:266`), and supplies TLS, the
  authenticator interceptor, `max_request_body_size`, gzip/zstd decompression, CORS
  and `include_metadata` — all stock, all reused. The shipped pipeline sets
  `include_metadata`, so request headers reach the processors as client metadata
  over both protocols (§4.3 reads one).
- **Dispatch by request, not by port.** HTTP/2 requests whose `Content-Type` starts
  with `application/grpc` go to `grpc.Server.ServeHTTP` (grpc-go's handler-transport
  mode; it uses the request context, so the auth context set by the interceptor
  reaches the gRPC handlers). `POST /v1/{traces,logs,metrics}` with
  `application/x-protobuf` or `application/json` go to HTTP handlers. Anything else:
  404 / 405 / 415.
- **Decoding is `pdata`'s, not ours:** `ptraceotlp.ExportRequest.UnmarshalProto/JSON`
  and the logs/metrics equivalents; responses marshalled in the requested encoding.
  The gRPC services are `p*otlp.RegisterGRPCServer` with three small `Export`
  handlers. Consumer errors map exactly as the stock receiver's do: an error carrying
  a gRPC status keeps its code — an upstream's permanent `InvalidArgument` reaches the
  client as `400` / `InvalidArgument`, a retryable `Unavailable` as `503` /
  `Unavailable` with the upstream's `RetryInfo` passed through as `Retry-After` — a
  permanent error with no status is the collector's own fault (`500` / `Internal`),
  and anything else is `503` / `Unavailable`. The shipped pipeline queues in front of
  the exporter, so in it the client sees the receiver's own answers and the queue's —
  a full queue is `503` / `Unavailable`, retryable — but never the upstream's, which
  reaches the client only in a pipeline with no queue.
- **One cap, both protocols.** `max_request_body_size` bounds the decompressed body
  (`413` over HTTP — the stock receiver answers `400`). Over gRPC, confighttp's cap
  also counts the 5-byte frame header of the raw stream, so the gRPC server's
  `MaxRecvMsgSize` is the cap less 5: a gRPC message may be 5 bytes smaller than an
  HTTP body, and every oversized one is `ResourceExhausted`.
- **One listener, shared.** Every pipeline naming the receiver's configuration gets
  the same instance; a signal with no pipeline has no route, so it answers `404` over
  HTTP and `Unimplemented` over gRPC.
- **The error handler is where any status other than 401 for an authenticator error
  comes from.** `confighttp.WithErrorHandler` is consulted by the auth interceptor
  and the decompressor alike; this receiver's handler answers `503` with `Retry-After`
  for the extension's not-ready error and writes every other status it is handed
  unchanged — `401` for any other authenticator error, the decompressor's own for a
  bad or oversized body. The handler sees only the error text, so the not-ready error
  is a fixed string the extension and the receiver share as a constant
  (`oidcclientauth.ErrNotReady`).
- **Authenticator answers speak the client's protocol.** A gRPC client handed a
  plain-text HTTP `401` or `503` sees only the status — grpc-go reports
  `Unauthenticated` or `Unavailable` with a transport message and drops the body —
  so for a gRPC request the handler answers an authenticator error as a gRPC
  trailers-only response instead: `grpc-status` `Unauthenticated` with the refusal
  text, or `Unavailable` with `not ready` and a `RetryInfo`. Over HTTP a `401`
  carries `WWW-Authenticate: Bearer`, and a `503` `Retry-After` plus the same
  `RetryInfo` in its OTLP status body. The decompressor's answers are unchanged.
  Authenticator refusals are the authenticator's to count, so they never reach
  `otlpsingleport_requests_refused`.
- **Own telemetry:** the standard `receiver_accepted_*` / `receiver_refused_*` via
  `receiverhelper`, so dashboards built for stock receivers read this one unchanged,
  and `otlpsingleport_requests_refused{transport, reason}` for every request refused
  before the pipeline — which the stock receiver does not count. `reason` is a closed
  set: `method`, `media_type`, `body_too_large`, `decode`, `unknown_path`,
  `decompress`. Over gRPC, an RPC counts only if it failed before its handler ran; a
  failure the pipeline returns is `receiver_refused_*`.

**Why the receiver is ours.** The stock OTLP receiver builds a `*grpc.Server` and an
`*http.Server` and calls `net.Listen` twice (`otlpreceiver/otlp.go:117,172`), so it
cannot serve both on one port. The protocols can: ALPN negotiates `h2` / `http/1.1`
on one TLS socket, and `grpc.Server.ServeHTTP` runs gRPC inside an ordinary HTTP/2
server. This receiver is that composition. If upstream ever grows a shared listener,
the stock receiver replaces it with no configuration change.

### 4.2 `oidcclientauth` — the authenticator extension

Implements `extensionauth.Server`.

- **Token source:** `Authorization: Bearer …`, and nothing else. There is no cookie
  form, so the receiver is never a target for an ambient credential: no CSRF position
  to hold, no `SameSite` requirement on the app, and the 415 on non-OTLP content types
  is a plain dispatch rule rather than a defence. A browser client therefore holds an
  access token it can put in a header, and flushes on unload with
  `fetch(…, { keepalive: true })`, which carries headers where `navigator.sendBeacon`
  cannot.
- **Validation:** discovery with `github.com/coreos/go-oidc/v3` at startup, with
  background retry on failure (the not-ready error meanwhile, which the receiver
  answers as 503 — §3.3 — never a crash) until discovery and the first JWKS load have
  both succeeded; a JWKS cache refreshed once on an unknown `kid` (at most once per
  10 s, since the lookup precedes signature verification and any client can present
  a made-up `kid`) and re-read every `OIDC_JWKS_REFRESH`, so a key rotated in needs
  no restart and a key removed stops being trusted within the interval; `aud` must contain `audience`; RS256/384/512 and ES256/384/512;
  required `exp` / `iss` / `aud`. Then `scope` (or an array `scp`) must contain
  `required_scope`. go-oidc's `IDTokenVerifier` is for ID tokens and its
  `RemoteKeySet` neither tells an unknown `kid` from a bad signature nor reports when
  its keys have loaded, so the key set and the access-token rules are the
  extension's own, on `go-jose` (which go-oidc uses).
- **Required claims** (`required_claims`, default `sub`, `preferred_username`) must be
  present and non-empty; otherwise the 401 body is `missing claim: <name>`.
- **Auth context:** every claim in `claim_attributes` (default `sub→user.id`,
  `preferred_username→user.name`, `email→user.email`, `name→user.full_name`; optional
  ones only when present) plus every key of `resource_attributes`, a static map the
  deployer sets so the deployment, not the client, states them.
- **Own telemetry:** `oidcclientauth_rejections{reason}` (on `:8888` as
  `otelcol_oidcclientauth_rejections`, named like the receiver's counter) with a
  bounded reason set (`no_token`, `invalid_token`, `missing_scope`, `missing_claim`,
  `not_ready`); one rate-limited warning per reason, carrying the count it
  suppressed and never the token; one warning per JWKS key it ignores, naming its
  `kid` and why, when a read first finds it.

**`resource_attributes` is optional; `deployment.environment.name` and the estate's
path marker (`telemetry_source=client`) are its usual content.**
Every key given is **overwritten** on every resource — as built, the shipped pipeline
sets `CLIENT_RESOURCE_ATTRIBUTES` with the stock `resource` processor from the literal
values (§5), and the authenticator's `resource_attributes` map is for a mounted
pipeline that wants them from `auth.<key>` — so a dev client cannot label spans
`prod` once the deployment has said which it is. The same processor deletes every
`claim_attributes` target from the resource, so identity is only ever the token's,
on the span or record. A key not given is left to the
client, like every other resource attribute. Two are deliberately never in this map:
`service.name` is the client's (bounded by `ALLOWED_SERVICE_NAMES`) and
`service.version` is the client build's; the deployment knows neither.

### 4.3 `clientclock` — the processor

A browser or a phone keeps its own time, seconds to days from the collector's. A
client span then no longer encloses its server child, and a device far enough behind
has its data dropped as older than `MAX_PAST_AGE`. Backends do no query-time
adjustment, so the correction happens here (the pattern of Sentry Relay's `sent_at`).

- **The header.** A client states its current time on every export as
  `x-client-time`: Unix nanoseconds, decimal, set afresh on each attempt so a retry
  carries a new value. Over gRPC it is metadata of the same name. The processor reads
  it from the request's client metadata, which the receiver's `include_metadata`
  fills.
- **One offset per request:** the collector's clock, read once when the request
  reaches the processor, less the stated time. Every span's start, end and event
  times and every log record's time and observed time move by it; a timestamp that
  is unset (zero) stays unset. Durations and the order of items in a request are
  preserved exactly.
- **The shift is recorded** on each span and record as `clock.offset_ms`, an integer
  of milliseconds, positive when the device was behind. Tempo and Loki keep no raw
  values, so this is the only record of a correction. It is the collector's
  attribute: whatever a client sent under that key — on the resource, the scope,
  the span or record, or a span event — is removed, corrected or not.
- **Bounded, and ignored beyond the bound.** An offset larger than `max_offset`
  (`MAX_CLIENT_CLOCK_OFFSET`, default `168h`) either way leaves the request's
  timestamps as sent. So does no header, and a header that is not exactly one
  positive decimal integer. The bound is a sanity limit rather than the trust
  boundary: the correction runs before the payload bounds (§5), so a corrected
  timestamp is confined to the same window an uncorrected one is, and the header
  gives a client no placement in time it could not already claim. `0s` corrects
  nothing: every request carrying the header is then counted `out_of_bounds`.
- **Accuracy.** The estimate is one-way: it includes the request's time in transit
  and the few milliseconds before the processor runs, so it shifts late by that much,
  never early. It cannot do the causality clamp a round-trip estimator on the client
  could. The collector's clock is the reference: a wrong host clock moves every
  corrected client onto it.
- **Own telemetry:** `clientclock_requests{signal, outcome}` (on `:8888` as
  `otelcol_clientclock_requests`), one count per request. `outcome` is a closed set:
  `corrected`, `no_header`, `invalid_header`, `out_of_bounds`; `signal` is `traces`
  or `logs`. No value a client sent is ever a label.
- **Not for metrics.** The metrics chain has no `clientclock`: datapoint times are
  left as sent.

**Why the processor is ours.** Stock processors can do the shift — `attributes` can
copy the header from the request's metadata and OTTL has the time arithmetic — but
they cannot count by outcome, cannot tell a malformed header from a missing one, and
read the clock once per statement rather than once per request.
[decisions/0002](decisions/0002-client-clock-processor.md) records the comparison.

## 5. The pipeline

All stock components, rendered from an embedded template at startup (§6).

- **The client's clock.** `clientclock` is first after `memory_limiter` in the
  traces and logs chains (§4.3), so everything below — `MAX_PAST_AGE`,
  `MAX_FUTURE_SKEW` — judges corrected timestamps: a device two days slow that says
  so is kept, and one that does not is dropped as it always was.
- **Traces and logs.** `attributes/identity` deletes whatever the client sent under
  each `CLAIM_ATTRIBUTES` target and upserts it from `from_context: auth.<target>`,
  so a claim the token lacks leaves the attribute absent rather than forged;
  `resource/identity` deletes every claim target from the resource and upserts the
  `CLIENT_RESOURCE_ATTRIBUTES` values onto it (as built: the stock `resource`
  processor with the literal values, not
  an auth-context copy lifted by `transform`, so no temporary copy ever exists; the
  authenticator's `resource_attributes` stays available to a mounted pipeline);
  and, ahead of identity in the chain (as built, so a dropped item costs nothing
  further), `filter/bounds` drops a resource whose `service.name` is outside
  `ALLOWED_SERVICE_NAMES` or absent, and spans and records older than `MAX_PAST_AGE`,
  while `transform/bounds` sets timestamps further ahead than `MAX_FUTURE_SKEW` to now. The collector
  stamps no fixed marker of its own: the client-origin attribute is one of the
  deployer's `resource_attributes` keys. No attribute count or length caps: the
  decompressed body cap and the edge rate limit bound cost, and span/log attributes
  are not labels, so they cannot cost cardinality. **What `filter` drops is not
  reported to the client.** The receiver has answered `200` by the time a later
  processor drops an item, so OTLP's partial-success response — which the
  `observability` skill's client reference asks for — cannot be produced here. This
  is the recorded deviation: the drops are visible in the filter processor's own
  metrics on `:8888`, and the allowed set is published to client authors up front.
- **Metrics — a separate, stricter chain.** No identity action at all, so `user.*` and
  `session.id` cannot reach a datapoint by construction. As built (`metrics.go`):
  `memory_limiter → filter/metrics → transform/metrics → resource/metrics →
  delta_to_cumulative`; `filter` applies `ALLOWED_SERVICE_NAMES` to the resource
  as the traces and logs chains do, and the metric-name allowlist; `transform` reduces
  the resource to `service.name` / `service.version` and keeps the allowlisted
  datapoint keys less any `user.*`, `session.*`, `enduser.*` key or claim target;
  `resource/metrics` then upserts `CLIENT_RESOURCE_ATTRIBUTES`. A structural test on
  the rendered goldens keeps identity out of the chain. `keep_keys` allowlists
  datapoint attribute keys (`ALLOWED_METRIC_ATTRIBUTE_KEYS`); `filter` allowlists
  metric names (`ALLOWED_METRIC_NAMES`); `delta_to_cumulative` has a hard `max_streams`
  so a client inventing series exhausts a counter, not the container; the resource is
  reduced to `service.name` / `service.version` and the keys of `resource_attributes`.
  Rejections are counted, so a client build that ships an unregistered metric is
  visible.
- `memory_limiter` first in every pipeline; the OTLP gRPC exporter (`otlp_grpc`;
  `otlp` is its deprecated alias from collector v0.161) or the OTLP/HTTP one
  (`otlp_http`), one per distinct upstream configuration (§6.2), each with
  `sending_queue` and `retry_on_failure`. An exporter serving every signal is plain
  `otlp_grpc`/`otlp_http`; otherwise its name lists the signals it serves
  (`otlp_http/logs`), so ids stay stable as pipelines are added.
- **Batching is the exporter's**, in its `sending_queue` (the `batch` processor is
  deprecated from collector v0.167.0): a batch is sent at 8192 items or after
  `BATCH_TIMEOUT`, whichever comes first, as the processor's was. Identity is
  materialised from context **before** the exporter, so batches need no partition by
  metadata and two tokens batched together keep their own. The queue is sized in
  items, as the batch is: an item keeps its place until the batch it joined has been
  sent or given up, through the `BATCH_TIMEOUT` window and every retry. A queue sized
  in requests would therefore fill with a healthy upstream, from small requests
  waiting in the open batch; in items the open batch holds less than one batch, and
  `UPSTREAM_QUEUE_SIZE` (default 100000) may not be under two batches (16384), one
  being sent and the next filling. A request is answered when it enters the queue:
  OK, or `503` / `Unavailable`, which the client's SDK retries, when it does not fit
  — the upstream slower than the traffic, or down. One export carrying more items
  than the whole queue gets the same retryable answer though it can never fit, even
  with the queue empty and the upstream healthy; the client retries it until its own
  timeout, and each retry is counted as a refusal at the queue. The body cap does not
  prevent it (4 MiB at the 16384-item minimum is about 256 bytes an item), so the
  queue must be sized above the largest export a client sends; refusing such an
  export as non-retryable is card #709. Behind the processor a full queue was invisible to the client, who was told
  OK and lost the data; what the upstream answers later is still not the client's to
  see (§4.1).
- `health_check` on `:13133`; own metrics on `:8888`.

## 6. Configuration

### 6.1 Configuration is rendered, not substituted

Stock `${env:…}` substitution yields strings only: it cannot turn `k=v,k=v` into a
`headers:` map, a comma list into `keep_keys([...])`, or a protocol choice into a
different exporter component. So the binary has a render step: `otlp-collector-oidc run`
reads the environment, renders the embedded `collector.yaml.tmpl`, validates the
result with the collector's own config loader, and starts the collector on it.
Setting `COLLECTOR_CONFIG` to a mounted file skips rendering entirely; the rendered
file and a mounted one reach the collector through the same file provider, so every
behaviour holds for both. The rendered YAML is written to
`/tmp/otlp-collector-oidc.yaml` (the temporary directory) and logged at debug, so
"what config am I actually running" is one command, and the startup line records the
source and the value every variable took.

Every value is rendered as a quoted scalar with `$` doubled, so no variable can inject
YAML or a `${…}` reference: a value reaches its component as the literal string the
deployer set. An empty variable counts as unset. Every missing or malformed variable
is reported at once, by name and value, before the collector is built; a value that
parses but that a component refuses (a body cap below 6, a negative skew) is the
component's own validation error.

### 6.2 Reference

All values are environment variables. **Required** means the process refuses to start
without it, naming the variable.

**Identity provider**

| Variable | Default | Meaning |
| --- | --- | --- |
| `OIDC_ISSUER_URL` | **required** | Exact `iss` value; discovery at `<issuer>/.well-known/openid-configuration` |
| `OIDC_AUDIENCE` | **required** | Value `aud` must contain — normally the provider's client id |
| `OIDC_DISCOVERY_RETRY` | `30s` | Background retry interval while discovery fails (requests get 503 meanwhile) |
| `OIDC_JWKS_REFRESH` | `10m` | JWKS re-read interval once loaded: the longest a removed key stays trusted. A failed re-read keeps the cache |
| `REQUIRED_SCOPE` | `telemetry:write` | Must appear in `scope` (or `scp`) |
| `REQUIRED_CLAIMS` | `sub,preferred_username` | Each must be present and non-empty |
| `CLAIM_ATTRIBUTES` | `sub=user.id,preferred_username=user.name,email=user.email,name=user.full_name` | Claim → span/log attribute; absent optional claims are skipped |
| `CLIENT_RESOURCE_ATTRIBUTES` | *(empty = client's values kept)* | `key=value,…` stamped onto every **client** resource, overwriting the client's; `deployment.environment.name` and the estate's path marker (`telemetry_source=client`) recommended. Not `OTEL_RESOURCE_ATTRIBUTES`, which describes the collector itself |
| `CLOCK_SKEW` | `60s` | Tolerance on `exp` / `nbf` / `iat` |
| `REJECTION_LOG_INTERVAL` | `60s` | At most one warning per reason per interval |

**Listener and TLS**

| Variable | Default | Meaning |
| --- | --- | --- |
| `LISTEN_ADDR` | `0.0.0.0:4318` | The one listener: TLS; OTLP/gRPC and OTLP/HTTP on the same port, told apart per request (h2 + `application/grpc` → gRPC; `/v1/…` → HTTP). Same authenticator on both |
| `TLS_CERT_FILE` | `/etc/otlp-collector-oidc/tls/cert.pem` | Embedded self-signed pair unless overridden |
| `TLS_KEY_FILE` | `/etc/otlp-collector-oidc/tls/key.pem` | Set together with `TLS_CERT_FILE` |
| `TLS_RELOAD_INTERVAL` | `1m` | The pair is re-read at the first handshake after this interval, so a rotated certificate needs no restart |
| `MAX_REQUEST_BODY_BYTES` | `4194304` | Cap on the **decompressed** body → 413 |
| `CORS_ALLOWED_ORIGINS` | *(empty = CORS off)* | For browsers on a different origin; comma-separated. Allows `Authorization`, `Content-Type`, `Content-Encoding` and `X-Client-Time` |

**Payload bounds (spans and logs)**

| Variable | Default | Meaning |
| --- | --- | --- |
| `ALLOWED_SERVICE_NAMES` | **required** | Regex; records whose resource `service.name` does not match are dropped and counted. `service.name` becomes a stream label downstream, so a client inventing names is a cardinality cost — a deployer who wants any name says so explicitly with `.*` |
| `MAX_FUTURE_SKEW` | `5m` | Timestamps further ahead are clamped to now |
| `MAX_PAST_AGE` | `48h` | Spans and log records older than this are dropped and counted (backend ingestion windows); a record with no timestamp is kept |
| `MAX_CLIENT_CLOCK_OFFSET` | `168h` | A request whose `x-client-time` header is within this of the collector's clock, either way, has every span and log record timestamp shifted by the difference, before the two bounds above, and recorded as `clock.offset_ms`; further off, the header is ignored and counted. `0s` corrects nothing, counting every request that carries the header as `out_of_bounds` (§4.3) |

**Metrics (separate pipeline, never carries identity)**

| Variable | Default | Meaning |
| --- | --- | --- |
| `ALLOWED_METRIC_NAMES` | *(empty = every client metric dropped)* | Regex allowlist of metric names |
| `ALLOWED_METRIC_ATTRIBUTE_KEYS` | *(empty = every datapoint attribute stripped)* | Comma-separated allowlist of label keys |
| `MAX_METRIC_STREAMS` | `2000` | `delta_to_cumulative` hard cap; the excess is dropped, not stored |
| `DELTA_MAX_STALE` | `10m` | Forget a stream not seen for this long |

**Resources and batching**

| Variable | Default | Meaning |
| --- | --- | --- |
| `MEMORY_LIMIT_MIB` | `64` | `memory_limiter` hard limit |
| `MEMORY_SPIKE_LIMIT_MIB` | `16` | |
| `BATCH_TIMEOUT` | `5s` | Longest a record waits in its exporter's batch |

**Upstream — the standard `OTEL_EXPORTER_OTLP_*` variables, SDK semantics**

| Variable | Default | Meaning |
| --- | --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | **required** | URL. `http://` → plaintext, `https://` → TLS. For `grpc`, `scheme://host:port` only (rendered to `endpoint` + `tls.insecure`); for `http/protobuf`, a URL with an optional path. Not required when every signal with a pipeline has its own |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `grpc` | `grpc` → `otlp_grpc`, `http/protobuf` → `otlp_http`. The SDK's `http/json` is not offered |
| `OTEL_EXPORTER_OTLP_HEADERS` | *(empty)* | `key=value,key2=value2`, percent-decoded → `headers:` — tenant ids, a hosted backend's token. A later duplicate name wins. Values are never logged or printed in an error, and the debug dump of the rendered configuration redacts them |
| `OTEL_EXPORTER_OTLP_TIMEOUT` | `10000` | Milliseconds, per the SDK spec, 1 to 3600000 |
| `OTEL_EXPORTER_OTLP_COMPRESSION` | `gzip` | `gzip` or `none` |
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | *(system roots)* | CA file → `tls.ca_file` |
| `OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE` / `_CLIENT_KEY` | *(empty)* | mTLS to upstream; set together |
| `OTEL_EXPORTER_OTLP_INSECURE` | `false` | Plaintext gRPC regardless of scheme (a deviation: the SDK applies it only to a scheme-less endpoint, which is not accepted here). It does not apply to `http/protobuf`, where the scheme alone decides: an inherited base value is ignored there; the signal's own `true` with an `https://` URL, or a base `true` with no gRPC signal, is refused |
| `UPSTREAM_TLS_INSECURE_SKIP_VERIFY` | `false` | *(no SDK equivalent)* accept an unverifiable upstream certificate |
| `UPSTREAM_QUEUE_SIZE` | `100000` | *(no SDK equivalent)* items held per exporter and pipeline, each until its batch is sent or given up; at least 16384 (two batches); an export that does not fit, or carries more items than the queue, is refused as retryable and counted (§5) |
| `UPSTREAM_RETRY_MAX_ELAPSED` | `60s` | *(no SDK equivalent)* how long an export is retried before it is dropped and counted; `0s` = no limit. The retry backoff is capped at 30s, or at this when shorter |

**Per-signal overrides, exactly as the SDK spec defines them.** Each
`OTEL_EXPORTER_OTLP_*` variable above has `OTEL_EXPORTER_OTLP_TRACES_*`,
`OTEL_EXPORTER_OTLP_LOGS_*` and `OTEL_EXPORTER_OTLP_METRICS_*` forms that take
precedence for that signal, each variable on its own (a per-signal `_HEADERS` replaces
the base headers rather than merging). The `UPSTREAM_*` variables have no per-signal
form and apply to every exporter. The resolver (`internal/upstream`) resolves only the
signals that have a pipeline, so a signal without one cannot refuse startup or rename
an exporter; the renderer emits one exporter per distinct configuration and wires
each pipeline to its own; with no per-signal variable set, all share one. Per the spec, a per-signal HTTP endpoint is used verbatim (rendered
as `<signal>_endpoint`), while the base endpoint gets `/v1/<signal>` appended. Traces
can therefore go to Tempo directly and logs to Loki's OTLP endpoint with no collector
between. A CA or client certificate inherited from the base variables is ignored by a
plaintext signal; set per signal for a plaintext signal, or set on the base when every
signal is plaintext, it is refused as applying to nothing.

**Self-observability and escape hatch**

| Variable | Default | Meaning |
| --- | --- | --- |
| `HEALTH_ADDR` | `127.0.0.1:13133` | Liveness only; never checks upstream |
| `SELF_METRICS_ADDR` | `0.0.0.0:8888` | Prometheus scrape of the collector's own metrics |
| `LOG_LEVEL` | `info` | Applies to both outputs; at `debug` the rendered configuration is logged |
| `LOG_FORMAT` | `json` | Stdout encoding, `json` or `console` |
| `LOG_OUTPUT` | `both` | `both`, `otlp` or `stdout`. Own logs go to the logs upstream as OTLP unless `stdout`; stdout keeps a copy unless `otlp`. On a platform that also ships container stdout to the same store, pick one |
| `OTEL_SERVICE_NAME` | `otlp-collector-oidc` | This process's own `service.name` on its logs and metrics |
| `OTEL_RESOURCE_ATTRIBUTES` | *(empty)* | This process's own resource attributes, the SDK convention. Not what is stamped on client data — that is `CLIENT_RESOURCE_ATTRIBUTES` |
| `COLLECTOR_CONFIG` | *(empty = render the shipped pipeline)* | Path of a mounted pipeline that replaces the shipped one; nothing is rendered, and the custom components are still available to it |

**Trust roots are not a knob.** A provider or upstream signed by a private CA is
handled the standard Go way: mount the CA and set `SSL_CERT_FILE` or `SSL_CERT_DIR`.
`OTEL_EXPORTER_OTLP_CERTIFICATE` exists only because it is a zero-code passthrough of
the exporter's `tls.ca_file` and scoping trust to upstream alone is a real need.

The configuration reference, `docs/configuration.md`, is generated from one source —
the tags on the variable structs in `internal/render`, which hold each variable's
name, default, required-ness and description once — and CI fails if the template
renders a field that is not a variable, if a variable is not rendered, or if the
reference is stale.

## 7. The token profile — the contract with any OIDC provider

`docs/token-profile.md` states exactly what is accepted, so a third party can
configure their provider without reading Go. It is normative; the extension's tests
are its conformance suite; every rejection's 401 body names the failed rule, so a
misconfigured provider diagnoses itself with one `curl`.

- **What:** a JWS compact-serialised **access token** (RFC 9068 shape). An ID token is
  not accepted (it carries no `scope`); an opaque access token is not accepted.
- **Delivery:** `Authorization: Bearer <jwt>`. Nothing else is read: a token in a
  cookie or a query parameter is `no token`.
- **Header:** `alg` ∈ {RS256, RS384, RS512, ES256, ES384, ES512}; `kid` must match a
  key in the JWKS published via discovery. `none`, HS*, and an unknown `kid` (after one
  JWKS refresh) are rejected.
- **Registered claims:** `iss` — exact string equality with `issuer_url`; `aud` —
  string or array, must contain `audience`; `exp` — required, with `clock_skew`
  tolerance; `nbf` / `iat` honoured when present.
- **Authorisation:** `scope` — a space-delimited string that must contain
  `required_scope`; an array-valued `scp` is accepted as equivalent.
- **Identity, required:** `sub` and `preferred_username`, non-empty → `user.id`,
  `user.name`. **Optional:** `email` → `user.email`, `name` → `user.full_name`. Any
  other claim is ignored.
- **Failure catalogue** (the body text is the contract; `docs/token-profile.md` lists
  every rule's text). Every refusal of a token is **401**: `no token` · `invalid token: <reason>` · `missing scope: telemetry:write` ·
  `missing claim: preferred_username`. One answer is not a refusal and is **503** with
  `Retry-After`: `not ready`, while the JWKS has not yet loaded (§3.3) — the only
  status a client should back off and retry rather than fix.

## 8. Provider and proxy guides

`docs/providers/authentik.md` is the reference provider guide and ships a blueprint so
the setup is reproducible: a `telemetry:write` scope mapping; a public OAuth2/OpenID
provider with `authorization_code` + `refresh_token` declared explicitly, a signing
key (what makes the access token a signed JWT), `sub_mode: hashed_user_id` never
changed afterwards, and the `openid` / `profile` / `email` / `telemetry:write`
mappings; an application whose slug fixes the issuer URL; a group with a policy
binding as the "who may send" switch; the collector settings that follow; and a
verification recipe reading the 401 bodies. Other providers get a page each as they
are needed.

`docs/proxies/traefik.md` states the generic proxy contract first (§3.2), then Traefik
exactly: one service on the container's port with a `serversTransport` that accepts
its certificate; a router for `/v1/…` (with `stripprefix` when mounted under a path)
and one for `/opentelemetry.proto.collector` (never stripped); rate limiting on both.

## 9. Acceptance tests

- **Extension unit**, only for what cannot be observed from outside: optional claims
  absent → no attribute; `claim_attributes` and `resource_attributes` land in the
  auth context (an empty map means no resource action); the warning window's edge.
  Everything else — the bearer path, a token presented any other way (cookie, query
  parameter) → `no token`, every rule of the token profile, counter labels bounded,
  one warning per reason — is the integration table.
- **Receiver** (integration, like everything observable from outside):
  dispatch (h2 + `application/grpc` → gRPC; `/v1/*` + protobuf/JSON
  → HTTP; other paths 404, methods 405, content types 415); every signal in every
  encoding, gzip and plain; permanent vs retryable upstream errors → `400` / `503`
  and `InvalidArgument` / `Unavailable`, observed through a pipeline with no queue;
  the error handler: the not-ready error → `503` with `Retry-After`, every other
  authenticator error → `401` with its text, a decompressor status passed through
  unchanged; the auth context is visible inside a gRPC handler;
  `receiver_accepted_*` / `refused_*` counted.
- **Renderer:** golden files per environment shape, each `OTEL_EXPORTER_OTLP_*`
  translation, every golden file loaded by the collector's own validation.
- **Integration** (the built binary as a subprocess, an httptest OIDC issuer,
  in-process gRPC sinks, **HTTPS** with a test certificate, every core scenario over
  both HTTP and gRPC on the same port, and a check that only one port is open):
  OTLP/JSON and gzipped protobuf with a bearer arrive carrying `user.id`,
  `user.name`, the static resource attributes; forged identity and resource values
  overwritten; `service.name`
  outside `ALLOWED_SERVICE_NAMES` dropped, `.*` admits any; far-future start clamped;
  no/invalid token, missing scope, missing claim → 401 with the named body and
  nothing at the sink; a 5 MiB gzip bomb → 413; a `text/plain` body with a valid
  bearer → 415; sink down → client status unchanged and
  the container stays healthy; issuer unreachable at start → process runs, health
  passes, 503 `not_ready`, recovery without restart. Metrics: an allowlisted metric
  arrives with no `user.*` / `session.*` even when sent; unknown name dropped;
  unknown key removed, datapoint kept; delta counter arrives cumulative; stream
  `max_streams+1` dropped; a table test proves no metrics processor references an
  `auth.` identity key. Per-signal routing: a `LOGS` endpoint override sends logs to a
  second sink while traces reach the first. Own logs: a rejection's warning arrives
  at the logs sink as an OTLP record identified as `otlp-collector-oidc`, following
  the `LOGS` override; with the sink down the process still starts and stdout still
  carries the line. Client clock (`TestClientClock`, both protocols): a request
  whose `x-client-time` is 10 minutes behind, or ahead, lands in the collector's
  receive window with its duration and its event's place intact and
  `clock.offset_ms` on the span and the record; a device slower than `MAX_PAST_AGE`
  that states its time is kept, and the same device silent is dropped; no header, a
  malformed one (not a number, empty, a fraction, negative, zero, too large, sent
  twice) and one beyond `MAX_CLIENT_CLOCK_OFFSET` (milliseconds among them) each
  leave every timestamp exactly as sent and are counted under their outcome; a
  client's own `clock.offset_ms` never arrives, from any level; a request of
  several resources, scopes, spans and records moves as one, by one offset; with
  `MAX_CLIENT_CLOCK_OFFSET=0s` a stated time is ignored and counted
  `out_of_bounds` (`TestClientClockOff`); metric datapoints are not moved;
  with nothing configured a device three days behind is corrected; a CORS
  preflight may ask for the header.
- **Image:** metadata and health checks; `docker run` with nothing mounted → 401 over
  the embedded certificate; a mounted pair → `curl --cacert` verifies the chain.
- **Behind Traefik** (a real Traefik container): an OTLP/HTTP export and an
  OTLP/gRPC export both reach the sink through the proxy. As built
  (`TestBehindTraefik`, Traefik 3.7.13 on the host network in front of the built
  binary, not the image — the same code, and the harness's sinks and issuer stay on
  loopback): the fidelity and token-profile tables run through it unchanged, once
  unprefixed with one router and once mounted at `/otlp` with the HTTP prefix
  stripped and gRPC routed separately; an unrouted path is the proxy's 404. The
  compose example's labels were proven once by hand against Traefik's Docker
  provider, both protocols answering the collector's `no token`.

## 10. Questions verified while building

**Resolved** (collector v0.167.0, grpc-go v1.85.0, Go 1.27; proven by the integration
suite, so a version bump re-proves them):

- `grpc.Server.ServeHTTP` inside the `confighttp` server serves unary `Export` for
  every signal, plain and `grpc-encoding: gzip`, byte-for-byte; the `cmux` fallback is
  not needed. The server's `otelhttp` wrapper keeps the `http.Flusher` gRPC requires.
- `confighttp`'s decompressor keys on `Content-Encoding` alone, which gRPC never sets,
  so gRPC frames pass through it untouched. Its body-size interceptor does wrap the
  gRPC request stream, bounding the raw bytes, frame header included; the gRPC
  server's `MaxRecvMsgSize` is therefore the cap less 5, so a message one byte over
  is `ResourceExhausted` compressed or not, rather than a stream read error.
- grpc-go calls no stats handler for an RPC to an unregistered service, so the
  receiver's unknown-service handler answers `Unimplemented` and counts it itself.
- HTTP/1.1 with `Content-Type: application/grpc` is not gRPC: it is dispatched as
  OTLP/HTTP and answers `404` on a gRPC path.
- The interceptor's plain-text `401` and `503` would reach a gRPC client as
  `Unauthenticated` and `Unavailable`, but without the refusal text, which grpc-go
  drops for a non-gRPC answer; so the error handler answers gRPC requests with a
  trailers-only gRPC status carrying it (§4.1). The integration suite asserts the
  exact text over both protocols.
- The receiver's `tls:` block reloads a mounted pair: `configtls`'s `reload_interval`
  re-reads it at the first handshake after the interval, rendered from
  `TLS_RELOAD_INTERVAL`. The non-root runtime user reads a mounted pair that is
  world-readable (the image smoke mounts one and verifies it with `curl --cacert`).
- `confighttp`'s CORS allows `Content-Type` implicitly only when `allowed_headers`
  is empty (rs/cors v1.11), despite its documentation; the renderer lists it.
- `client.FromContext(ctx).Auth` inside the handlers — gRPC through `ServeHTTP` and
  HTTP alike — carries the auth data the interceptor set: grpc-go's handler transport
  derives the stream context from the request's (observed at the sink over both
  protocols: identity stamping reads it, `TestIdentity`).
- authentik 2026.8.3 (`docs/providers/authentik.md`, verified end to end against a
  fresh instance): a provider without `signing_key` issues an HS256 access token, which
  the profile refuses as `unsupported alg`; the access token carries `scope` as a
  space-delimited string and `preferred_username`, `email` and `name` from the
  `profile` / `email` scopes; the `hashed_user_id` `sub` is unchanged by a rename, a
  validity change and a signing-key change.
- `delta_to_cumulative` converts delta sums, histograms and exponential histograms to
  cumulative, and passes cumulative input through (`TestMetrics`). It sweeps stale
  streams once a minute, so a stream is forgotten within `DELTA_MAX_STALE` plus a
  minute; a datapoint of a stream beyond `max_streams` is dropped and counted as
  `otelcol_deltatocumulative_datapoints{error="limit"}` (`TestMetricsStreamCap`).
- `deltatocumulative` is a deprecated alias of the processor's type,
  `delta_to_cumulative`, from collector v0.167.0, and naming a component by a
  deprecated alias logs a warning at startup that the own-logs export carries
  upstream. The shipped pipeline names it `delta_to_cumulative` (iteration 19), and
  startup carries no deprecated-alias warning (`defaultLogs`). The rename changes
  only the component id: the processor's own metrics keep their
  `otelcol_deltatocumulative_*` names, and no query in the dashboard, alerts or
  runbook selects a `processor` label.
- OTTL time arithmetic works on the pinned version: `span.start_time < Now() -
  Duration("48h")` and `set(span.start_time, Now()) where span.start_time > Now() +
  Duration("5m")` (and the `log.time` forms) drop and clamp as written, proven end to
  end by `TestBounds`. `IsMatch` finds a match anywhere, so the renderer anchors
  `ALLOWED_SERVICE_NAMES` (`^(?:…)$`), and guards it with `IsString` so a non-string
  `service.name` is dropped rather than an evaluation error.
- The `attributes` processor skips an upsert whose `from_context` key is absent
  (`coreinternal/attraction`, v0.167.0), so an optional claim needs no empty default;
  a delete before each upsert removes a client's forged value.
- The collector supports an OTLP exporter under `service::telemetry::logs::processors`
  (file format 0.3). Its export failures go to the SDK's error handler, which the
  collector points at its stdout-only logger, built before the OTLP tee: they never
  re-enter the export. An unreachable upstream delays neither startup nor a request;
  it does fail the collector's shutdown flush, which the run command reports as a
  warning.
- The SDK's OTLP log exporter reads `OTEL_EXPORTER_OTLP_*` from the environment as
  defaults beneath its configuration (a base CA turned a plaintext `LOGS` override
  into TLS). The run command therefore unsets every variable it has interpreted —
  the upstream family, `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` — once the
  configuration is rendered, so nothing reads them twice; a mounted configuration
  keeps them for its `${env:...}`. With no trace processors, the collector emits no
  self-traces and reads no trace exporter variables.

- Exporter-level batching (`sending_queue::batch`, iteration 16) replaces the
  deprecated `batch` processor without its startup warning (`defaultLogs`). The
  batch window starts at a batch's first item, so exports within `BATCH_TIMEOUT` of
  it reach the upstream as one request, each keeping its own identity
  (`TestIdentityBatched`). The client's answers through the queue, over both
  protocols: OK while the upstream is down and while it refuses permanently
  (`TestShipped`), `503` / `Unavailable` naming the full queue once
  `UPSTREAM_QUEUE_SIZE` items wait on the dead upstream, and for one export larger
  than the queue (`TestUpstreamQueueFull`). With a healthy upstream the smallest queue
  accepts more single-span exports than its size inside one `BATCH_TIMEOUT` window
  (`TestUpstreamQueueHealthy`); a queue of one batch refuses there, since the batch
  being sent keeps its places while the next fills.

- `include_metadata` on the receiver's `confighttp` server puts the request's
  headers in `client.Info.Metadata` for every processor, over OTLP/HTTP and — since
  grpc-go's handler transport derives the stream context from the request's, and
  gRPC metadata is HTTP/2 headers — over gRPC through `ServeHTTP` alike, a
  repeated header arriving as two values on both (`TestClientClock`). Stock
  processors could shift timestamps from it on the pinned release (`attributes`
  `from_context: metadata.<header>`; OTTL `Unix(0, Int(…))`, `Now()` and time
  arithmetic) but not count the outcomes, which is why `clientclock` exists
  ([decisions/0002](decisions/0002-client-clock-processor.md)).

**Open:** nothing, as of iteration 20. The validated-token cache (ADR-0001's
performance lever) is post-MVP work, taken up only once measured.

