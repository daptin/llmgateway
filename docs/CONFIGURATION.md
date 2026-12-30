# Catalog invocation policies and composed guardrails

The requested public model owns invocation behavior. `catalog.Model.Invocation`
is an `InvocationPolicy`, captured in the immutable catalog snapshot. All routes,
including fallback models, use that requested policy. `catalog.Deployment.Circuit`
is a `CircuitPolicy` belonging to the selected deployment. These settings use the
existing engine paths for HTTP, Invoke and Stream; hosts do not construct an
engine per model or mutate engine options per request.

## Defaults and validation

Zero fields inherit the matching engine constructor option, then the bundled
default below. `StreamKeepalive` is an HTTP-only override: zero inherits the
existing protocol `Options.StreamKeepalive` default (15 seconds). Negative values
are invalid. Zero does not disable a feature;
cache eligibility remains controlled by the existing `exact_cache` model
capability and guardrail cache stability. Durations are Go `time.Duration` values.
Hosts should translate their administrative units explicitly.

| Invocation field | Bundled default | Validation/meaning |
|---|---|---|
| MaxAttempts | 3 | 1–12 total upstream attempts, including the first, across the complete route/fallback plan. |
| BaseRetryDelay | 100 ms | Positive; exponential retry backoff. |
| MaxRetryDelay | 2 s | At least BaseRetryDelay; also caps RetryAfter. |
| RequestTimeout | 120 s | At least 1 ms; bounds normalization, authorization, checks, cache/admission and inference after model lookup. |
| FirstEventTimeout | 30 s | At least 1 ms; bounds the first semantic stream event. |
| StreamIdleTimeout | 60 s | At least 1 ms; bounds subsequent upstream stream reads. |
| StreamKeepalive | HTTP default (15 s) | Zero inherits the protocol default; an explicit value must be at least 1 ms. Controls client SSE heartbeats before the first semantic event and between events. |
| FinalizationTimeout | 5 s | Any positive Go duration, including sub-millisecond values; completion/cancellation accounting and stored-response writes use the requested model's captured budget independently of request cancellation. |
| CacheTTL | 5 min | Positive response-cache lifetime. |
| CacheTimeout | 250 ms | Positive cache-port Get/Set/Delete operation budget. |
| CacheFillWait | 5 s | Positive maximum coalescing wait; expiry permits independent inference through normal admission. |
| MaxCacheEntryBytes | 8 MiB | Positive serialized response entry bound on reads and writes. |

Explicit request output-token limits still precede model `DefaultParameters`,
then the engine's 4096-token default. No second output-default policy is added.
Deployment request/connect timeouts still bound each adapter attempt. An earlier
incoming context deadline always wins. Only retryable failures can advance to the
next route; streaming never retries after semantic output is committed. Admission
reserves the bounded complete plan. Terminalization uses the requested model's
separate finalization deadline even when request cancellation has occurred.
Deployment coordination and health-probe cleanup retain their existing engine
infrastructure budget.

`protocol/openai.Options.TotalRequestTimeout` is now an optional explicit HTTP
cap. Zero leaves inference deadlines to the model/engine, so an implicit protocol
default cannot truncate a longer model policy. Models, Files, Batches, and stored
Response GET/DELETE operations retain a two-minute context deadline when this
option is zero. A positive explicit cap still bounds the whole HTTP request, and
negative values are invalid. Hosts retain
responsibility for server-wide request-body/read limits. Explicit model keepalive
intervals take precedence over the protocol default, including longer intervals.
The HTTP adapter receives the interval from the same captured model snapshot as
stream setup; it does not resolve a second snapshot. Hosts calling
`protocol/openai.NewHandler` directly implement its stream-policy notification
callback; the normal `Engine.Handler` composition supplies the local adapter.

| Circuit field | Bundled default | Validation |
|---|---|---|
| Failures | 5 | Positive retryable-failure threshold. |
| Window | 30 s | Must cover Cooldown. |
| Cooldown | 15 s | At least 1 s. |

Circuits, half-open probes, health protection and rate cooldowns continue using
the host's shared deployment-keyed counter store. Configuration changes do not
reset existing counters or leases: existing entries keep their expiry, and new
entries use the captured deployment policy. A successful probe clears failures.

Reload compiles and validates the whole candidate before activation. Invalid
updates retain the last valid runtime and report degraded readiness. In-flight
requests retain both the model policy and deployment policies they captured;
subsequent requests use the newly activated snapshot. Cache keys retain their
existing revision/model/principal isolation. Model authorization still precedes
cache lookup, admission and provider work.

## Boolean guardrails

Register `guardrail.CompositeFactory{Registry: registry}` under `composite` in
the same registry as the leaf factories. A composite config contains `all` (AND)
or `any` (OR) arrays; leaves contain `kind` and the registered checker's `config`.
For example, require A OR forbid X:

```json
{
  "any": [
    {"kind": "phrase", "config": {"mode": "allow", "patterns": ["A"], "case_sensitive": true}},
    {"kind": "phrase", "config": {"mode": "deny", "patterns": ["X"], "case_sensitive": true}}
  ]
}
```

Nest `all` and `any` directly. Groups must be nonempty and have exactly one form;
unknown fields/kinds, invalid leaves and opaque nested `kind: composite` leaves
are rejected during activation. Configuration is limited to 64 KiB, 64 conditions
including groups, and depth 8 including the root. Standalone checker behavior and
phrase substring/case rules are unchanged. Bounds leaves require input phase.

Evaluation short-circuits in configured order. A leaf error is an evaluation
error, never an ordinary false condition; it stops evaluation and follows the
root policy's fail mode. A prior decisive branch can skip later leaves. The root
policy owns phase, timeout, fail-open/closed and audit-only behavior for the whole
tree. Ordinary Boolean denial still rejects under fail-open. Cancellation is
checked between conditions; HTTP checkers also obey the evaluation context.

Streaming support and cache stability require every leaf to support them. Thus
an HTTP leaf disables cache eligibility, and phrase/regex/HTTP output policies
reject streaming before provider work. Composite cleanup follows its leaf
checkers' connection lifecycle. Telemetry reports the bound policy identifier,
phase and outcome, without adding extracted text or nested content retention.

## Tool continuation normalization

The OpenAI-compatible adapter drops an empty assistant text part when the same
message contains tool calls. Both `content: ""` and `content: null` can therefore
round-trip through persisted canonical history and pass continuation validation.
Tool calls, opaque continuation metadata and correlated tool results remain
unchanged. A message with neither content nor tool calls is still invalid.
