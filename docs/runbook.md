# Runbook

What each alert in [`alerts/otlp-collector-oidc.yaml`](../alerts/otlp-collector-oidc.yaml)
means and what to do, and the one alert a deployer writes for themselves
([Ingest volume](#ingest-volume)). The [dashboard](../dashboards/otlp-collector-oidc.json) has a
panel for each. Health (`:13133`) never follows the upstream or the provider, so
none of these is fixed by restarting the container unless the entry says so.

## OTLPCollectorOIDCAbsent

**Means:** an environment that reported `target_info` within the last day has not
for ten minutes. Either the process is gone, or its `:8888` is no longer scraped. It
keeps firing for up to a day of outage.

**Check first:** is the container running and healthy (`docker ps`, the image
`HEALTHCHECK`)? If it is, the scrape broke: the target list of whatever scrapes
`:8888`, and whether `SELF_METRICS_ADDR` still points where it scrapes.

**False positive:** an environment deliberately retired. It clears a day later;
silence it until then.

## OTLPCollectorOIDCNotReady

**Means:** clients are answered `503 not ready` (gRPC `Unavailable`): the OIDC
provider's discovery document or keys have not loaded. Every client export is
refused, and clients back off and retry.

**Check first:** the collector's own logs for `OIDC discovery failed`, which names
the error. From the container, is `OIDC_ISSUER_URL/.well-known/openid-configuration`
reachable, and does its `issuer` equal `OIDC_ISSUER_URL` exactly? If the error is
`JWKS has no public signing key`, the provider answers but publishes no key the
collector can use, most often because its only signing key is an RSA key over 4096
bits ([token profile](token-profile.md)); the `Ignoring a JWKS key` warning names
each key it skipped by `kid`, with `reason` (and go-jose's `error` for a key it
could not parse). Give the provider a key of 4096 bits or fewer, or an EC key. The
collector retries every `OIDC_DISCOVERY_RETRY` and recovers by itself once the provider
answers; restarting does not help.

**False positive:** a few minutes after a deploy while the provider itself starts.

## OTLPCollectorOIDCTokensRefused

**Means:** tokens are refused for a reason one misconfigured client would not
explain, sustained. The `reason` label says which rule:

- `missing_claim` — the provider stopped emitting a claim in `REQUIRED_CLAIMS`
  (a scope mapping removed or renamed). The warning in the collector's logs names
  the claim.
- `missing_scope` — tokens no longer carry `REQUIRED_SCOPE`: the scope was removed
  from the client, or its mapping changed.
- `invalid_token` — signature, issuer, audience or expiry. After a provider key
  rotation the collector refreshes on an unknown `kid` by itself; a sustained rate
  usually means an `OIDC_AUDIENCE` or issuer mismatch after a provider edit, or
  clients with badly skewed clocks (`CLOCK_SKEW`). A sustained `unknown kid` with
  the key present in the provider's JWKS means the collector does not use that key
  for the token: the key is one it ignores (an RSA key over 4096 bits among them,
  see [the token profile](token-profile.md)), or the JWKS states an `alg` for it
  that the token's header does not match. An ignored key is named once, when a JWKS
  read first finds it, by the `Ignoring a JWKS key` warning with its `kid` and
  `reason`.

**Check first:** the rate-limited `Refused a request` warnings in the collector's
logs, which carry `reason` and the failing rule, never the token. Mint a token as a
client would and compare it with [the token profile](token-profile.md).

**False positive:** a scanner or a stale client sending garbage. The threshold
(0.1/s for 15 minutes) is meant to sit above that; raise it if a known client is
the cause.

## Dropped by the bounds (dashboard panel, no alert)

**Means:** spans and log records dropped after the client was answered `200`: a
resource whose `service.name` does not match `ALLOWED_SERVICE_NAMES` (or has none), or
a timestamp older than `MAX_PAST_AGE`. The client is never told, so the panel is the
only place it shows.

**Check first:** a new client build shipping an unregistered `service.name` is the
usual cause: publish the allowed set to client authors, or widen
`ALLOWED_SERVICE_NAMES`. A steady trickle of old records is a client flushing a
backlog after being offline longer than `MAX_PAST_AGE`.

**Why no alert:** the fix is the client author's, not the operator's; an alert would
page someone who cannot act on it.

## Client clock not corrected (dashboard panel, no alert)

**Means:** on the **Client clock** row, every trace and log request is counted by
what was done with its `x-client-time` header, the client's own clock as Unix
nanoseconds. Only `corrected` requests have their timestamps shifted onto the
collector's clock, each span and record carrying the shift as `clock.offset_ms`. The
rest arrive as the client stamped them, and the payload bounds then judge those
timestamps: a slow device's data is dropped as older than `MAX_PAST_AGE` (*Dropped by
the bounds* rises with it), and a fast one's, beyond `MAX_FUTURE_SKEW`, is set to now.

- `no_header` — the client does not state its time. Expected from a client build
  that predates the header, and from any stock SDK.
- `invalid_header` — the header is not one positive decimal integer: sent twice,
  empty, a fraction, a date string.
- `out_of_bounds` — the stated time is further from the collector's clock than
  `MAX_CLIENT_CLOCK_OFFSET`. Almost always a client sending milliseconds
  (`Date.now()`) or seconds rather than nanoseconds; otherwise a device whose clock
  really is that wrong. With `MAX_CLIENT_CLOCK_OFFSET=0s`, the correction switched
  off, every request carrying the header is counted here, and that is expected.

**Check first:** which client build started it (the upstream's `service.version`).
For a correction that looks wrong in a trace, read `clock.offset_ms` on the span: it
is the shift applied, in milliseconds, positive when the device was behind. It
includes the request's upload time, so it runs late by that much, never early. A
`clock.offset_ms` that grows with the age of a page or an app session, with data
landing ever later and finally flattened to now by `MAX_FUTURE_SKEW`, is a client
that set `x-client-time` once — a static exporter `headers` object — instead of on
every attempt: each request then states a staler time, and is counted `corrected`,
so the panel does not show it. If
the collector's own clock is wrong, every client is "corrected" onto it: check the
host's time synchronisation when `clock.offset_ms` is large and alike across
unrelated devices.

**Why no alert:** the fix is the client author's; the operator's only lever is
`MAX_CLIENT_CLOCK_OFFSET`, and `0s` turns the correction off.

## Client metrics dropped or capped (dashboard panels, no alert)

**Means:** on the **Client metrics** row, *Dropped by name* is client datapoints for a
metric outside `ALLOWED_METRIC_NAMES` (a client build shipping an unregistered metric),
or from a resource whose `service.name` is outside `ALLOWED_SERVICE_NAMES` — compare
with *Dropped by the bounds*, which rises with the latter for the same client;
*Streams tracked* at its limit, with `limit` refusals on *Datapoints converted and
refused*, is a client inventing series — usually a datapoint attribute that should not
be on the allowlist, or a new one with unbounded values.

**Check first:** which client build started it (the upstream's `service.version`). Add
a legitimate metric to `ALLOWED_METRIC_NAMES`, or a legitimate service to
`ALLOWED_SERVICE_NAMES`; for a stream-cap hit, find the key and
take it off `ALLOWED_METRIC_ATTRIBUTE_KEYS` rather than raising `MAX_METRIC_STREAMS`.
A stream is forgotten `DELTA_MAX_STALE` (plus up to a minute) after its last datapoint.

**Why no alert:** the fix is the client author's, or an allowlist change; neither
wants a page.

## OTLPCollectorOIDCExportDropped

**Means:** telemetry is being lost on the way upstream, at the `exporter` label:
exports given up after `UPSTREAM_RETRY_MAX_ELAPSED`, or refused because the
sending queue (`UPSTREAM_QUEUE_SIZE`) was full. What was given up had been
answered `200`, so it is gone; what the full queue refused was answered `503` /
`Unavailable`, which an SDK retries and a client that does not retry loses.

**Check first:** is the upstream up and reachable from the container
(`OTEL_EXPORTER_OTLP_*`, the per-signal overrides)? The collector's logs say
`Exporting failed` with the upstream's error. A TLS error means the CA
(`OTEL_EXPORTER_OTLP_CERTIFICATE`, `SSL_CERT_FILE`) or the client certificate;
`Unauthenticated` from the upstream means `OTEL_EXPORTER_OTLP_HEADERS`. The
**Queue fill** panel near 1 means the upstream is slower than the traffic, or
down. Do not restart the collector: it drops what is queued. Fix the upstream and
the queue drains by itself. Refusals at the queue with the **Queue fill** panel
low and the upstream healthy mean a client sends single exports carrying more
items than `UPSTREAM_QUEUE_SIZE`: they never fit, and the client retries them
until its own timeout. Raise `UPSTREAM_QUEUE_SIZE` above the largest export, or
have the client send smaller batches.

**False positive:** a short upstream restart longer than the retry window.

## Ingest volume

**Not shipped as a rule**, because its threshold is the deployer's: what is
normal depends on how many users a product has and how much each client sends.
A public ingest lets anyone holding a valid token spend your storage and egress,
so every deployment on a public path should still carry an alert on the volume
it accepts, on the accepted rate this collector exports:

```promql
sum by (deployment_environment_name) (
  (
    label_replace(rate(otelcol_receiver_accepted_spans[10m]), "signal", "spans", "", "")
    or label_replace(rate(otelcol_receiver_accepted_log_records[10m]), "signal", "log_records", "", "")
  )
  * on (job, instance) group_left(deployment_environment_name) target_info{service_name="otlp-collector-oidc"}
) > <a few times the busiest normal hour>
```

`label_replace` keeps the two signals' series apart: `rate()` drops the metric
name, and without a label of their own they would collide. Client metric points
are left out because the allowlists drop them by default; add
`otelcol_receiver_accepted_metric_points` the same way once you open them.

Point the rule's runbook link here.

**Means:** clients are sending more than they normally do, and the upstream is
storing it. Every accepted request carried a valid token, so this is either a
client build that emits far more than it should, or a user (or a stolen token)
spending your storage and egress. The edge's rate limit bounds it per source
address; it does not bound a crowd.

**Check first:** the **Accepted from clients** panel, by signal, and when it
started. Then who: with the default `CLAIM_ATTRIBUTES` the stored spans and logs
carry `user.id` and `user.name` (or whichever attributes you mapped the claims
to), so group the upstream's data by those and by `service.name` and
`service.version` over the window. One `service.version` is a client build — the
fix is the client author's. Everyone at once is a client release that regressed.
One user is a stolen or abused token: take them out of whatever lets the provider
issue them a token (the group bound to the application, in the
[authentik guide](providers/authentik.md)), which stops their **next** token.
The collector has no revocation check, so a token already issued stays valid
until its `exp` — the provider's access-token lifetime; if that cannot wait, use
the emergency stop.

**The emergency stop** is stopping the collector container: every client of that
environment is refused at once, clients drop their events and carry on, and
nothing else is affected. There is no per-user or per-service switch.

**False positive:** a genuine rise in users. Raise the threshold, deliberately.
