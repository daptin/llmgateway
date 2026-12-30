# Typed decision inference

The canonical `decision` operation evaluates shared text/JSON state against
named `choice`, `score`, and `noul` questions. `POST /v1/systemone` and the
exported `openai.DecodeDecisionRequest` produce the same canonical request for
`Engine.Invoke`. The existing batch validator accepts this endpoint as well.

Register `openaicompat.Factory{}` for provider type `typesafe`. This provider
defaults to `https://api.typesafe.ai/v1` and advertises decision inference only.
Its credential is the existing adapter secret containing the API key. Hosts
can also register `openai-compatible` with a base URL serving the same decision
protocol. Both reuse existing HTTP transport restrictions, response bounds,
timeouts, error normalization and idle-connection cleanup.

Configure model and deployment operations as `["decision"]`. Existing
invocation policy, deployment limits/prices and guardrails apply. There are no
decision sampling defaults. Deployment extension fields use the `decision`
parameter object and cannot override `model`, `state`, `questions`, streaming,
or token controls.

Example wire request:

```json
{
  "model": "ticket-decider",
  "state": {"message": "The invoice is wrong"},
  "questions": {
    "review": {"type": "noul", "instructions": "Does this need review?"}
  }
}
```

Choice criteria map named options to descriptions. Score criteria contain
2–10 ordered descriptions. Noul criteria, when present, contain `true` and
`false` descriptions. Instructions and descriptions accept strings, objects,
or arrays. The supported contract is based on the
[TypeSafe primitive documentation](https://docs.typesafe.ai/introduction/quickstart).

The canonical `DecisionResponse` retains the resolved upstream model and typed
answers. HTTP returns the public `model`, `upstream_model`, `answers`, and
`usage` with input/output/total token facts and the estimate marker. A noul
probability is not converted to a boolean. Choice/score confidence is retained
as reported; it is not a correctness guarantee.

Limits: 1 MiB request, 64 questions, 255 options per choice, 2–10 score levels,
and nonblank question/option names no longer than 200 bytes. Null state, scalar
numbers/booleans as state, unknown fields, duplicate keys and streaming are
rejected. Media and generation are outside this operation. No URLs in state
are fetched by the gateway.

Provider answers must match every submitted question ID/type and choice/score
answer space. Numeric fields must be present, finite, and in range; probability
distributions must normalize within 0.001. Score legends must match the
requested levels. Invalid answers return a provider error and cannot reach
application outcomes. Valid parsed usage is retained on malformed-answer
failures; otherwise the existing failure settlement estimate applies.

Phrase and regex guardrails inspect decoded JSON strings and typed answers.
Input token bounds use the request estimate. An output-token bounds guardrail
returns an error for decision requests, subject to its configured failure
policy, because this provider contract supplies no enforceable output bound.
HTTP and composite guardrails retain their existing canonical input/output.

Exact cache eligibility uses the model's existing opt-in policy. Keys include
state, the complete question definitions, catalog revision, model and the
existing principal scope. Cached answers are validated against the request;
host authorization is still evaluated before cache reuse.

The host receives ordinary admission/completion/cancellation and provider token
usage. Provider prices are configuration, including explicit zero rates; none
are embedded in this adapter. The request-byte estimate does not prove bounded
token exposure. For budgeted external calls, declare provider-contract ceilings
in the deployment parameters, separately from forwarded extension fields:

```json
{
  "decision_token_limits": {"input_tokens": 16384, "output_tokens": 1024},
  "decision": {}
}
```

The example counts are illustrative, not built-in Jev limits. The deployment
operator must use maxima guaranteed by its provider for this model, including
preprocessing and virtual output tokens. This configuration does not impose a
new cap on an upstream API that has no such control. Explicit output zero is
accepted only as an assertion of a zero-token contract, not inferred from a
zero output price. The limits never appear in provider request bodies.

The optional `adapter.UsageQuoter` supplies a local per-attempt upper bound from
this trusted configuration. The engine includes every possible retry/fallback
attempt and its rates in the existing admission quote. It sets `TokensBounded`
only when all external attempts are bounded. The host still owns admission and
settlement; adapter and host invocation interfaces are unchanged. Missing usage
retains that attempt's ceiling. A provider exceeding its declared ceiling
returns a provider error with reported usage and no usable answers; that
configuration or provider contract must be corrected. Quoting is not proof
that an incorrectly configured provider will honor its advertised contract.

Without configured bounds, strict budget admission remains denied. Validated
cache hits have known finite usage and no external provider work, so their
existing cached reservation can be bounded without a provider quote. No chat
emulation, automatic escalation or embedded inference runtime is introduced.

The conformance suite uses deterministic local providers. Live Jev qualification
requires host-supplied credentials and is not implied by the manifest's target
support status.
