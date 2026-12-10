# Dot Cloud account routing

In **Accounts**, edit a regular OpenAI OAuth account and enable **Use Dot Cloud bridge**. The switch defaults to off. Downstream API keys use their existing groups and account selection. To use a Claude model alias, configure the account's model mapping, for example `claude-opus-5-5` to `gpt-6.1-sol`.

## Docker deployment

Use the Sub2API image built from this branch. The Docker image bundles the Dot worker, which Sub2API starts on the first Dot request. Communication uses a private Unix socket. The worker uses the selected account's OAuth token and proxy to reach Dot Cloud. The account switch is the only Dot-specific setting required after deploying the image.

To build from source, run `docker build -t sub2api:dot-cloud .` from the repository root. For the existing Compose deployment, set `SUB2API_IMAGE=sub2api:dot-cloud` in its `.env`, then run `docker compose up -d sub2api` with its existing Compose file and project name. Former sidecar/profile settings can be removed from deployment configuration after the image is updated.

## Verify the bridge

Run **Test Account Connection** for the saved account with a model such as `gpt-6.2-sol`. The worker handles HTTP Messages, Chat Completions, and Responses. The dedicated `/v1/responses/compact` endpoint and Responses `compaction_trigger` use the same mapped text model for a model-generated handoff summary. Responses WebSocket ingress requires a different account. Dot continuation and pending tool state live in worker memory. After a restart, send complete conversation history to reestablish context.

## Group speed and client reasoning

The gateway's group settings select the speed tier before forwarding to Dot: **Force Fast** sends priority, translated to Dot fast; **Force Ultra Fast** sends ultrafast on eligible models/accounts. If both switches are enabled, eligible Ultra Fast takes precedence; otherwise the existing Fast fallback applies. OAuth-only restrictions, model/plan eligibility and global Fast/Flex filtering/blocking still apply. The worker honors the resulting canonical service_tier; DOT_BRIDGE_DEFAULT_SERVICE_TIER and stale client speed/serviceTier aliases cannot override it or restore a filtered tier. No group override means the gateway's permitted client tier is retained. The upstream response reports the actually applied tier.

Reasoning effort is independent of speed. The worker preserves downstream reasoning.effort, reasoning_effort or effort with existing normalization (ultra maps to max). Only an omitted/invalid effort uses DOT_BRIDGE_DEFAULT_EFFORT, whose existing fallback is max.

## Compaction compatibility

POST /v1/responses/compact returns response.compaction JSON. A compaction_trigger input on /v1/responses returns a compaction output item (including buffered SSE when stream=true). The same normal account model mapping, group speed policy and downstream reasoning effort apply; compact-only fallback model mappings are not used for Dot. Send full input history, not only previous_response_id. Summary turns never register client tools or execute historical tool calls.

Seeing `/v1/responses` in the gateway log does not by itself indicate a routing error. When streaming, an `input` item of type `compaction_trigger` starts compaction on that route. An input containing a previous `compaction` or `compaction_summary` **without** a trigger is a normal continuation, not a request to compress again. The streamed result carries the same replayable item in `output_item.added`, `output_item.done`, and `response.completed`.

If an older client saved only an empty item, the bridge first tries its completed copy in the same request. Otherwise it skips the item when other usable conversation input is supplied. If another provider created the item, Dot can use a readable `summary`, `content`, or `text`; with ciphertext alone, Dot cannot recover that earlier text. Provide full history if those earlier details are needed. Retrying the opaque item on `/compact` will not recover missing text.

This is lossy, model-generated text summarization, NOT native OpenAI encrypted reasoning compaction. The encrypted_content wire field carries a provider-specific dot-summary-v1 portable summary encoding (base64url, NOT encryption). It can be replayed through this bridge after restart without a cache; it is not portable to official OpenAI or other providers. Treat it as sensitive conversation data. Missing optional compaction without readable summary no longer rejects a request with other usable conversation input: it is skipped without adding prompt text. Requests over 500000 serialized UTF-8 history bytes are rejected instead of silently truncated. Images/audio are not interpreted by this text summary. Recheck critical facts after compaction.

## Reading a projected Sub2API checkpoint

No busy/overload flag, second account, or native fallback is needed. A selected
Dot OAuth account dispatches to the embedded HTTP worker directly. Dot checkpoints
use `dot-summary-v1:`. Locally synthesized DeepSeek and Grok checkpoints with a
bounded visible summary use `sub2api-compact-v1:` in this build: the bytes before
the first dot after the prefix are the base64url summary; bytes after it are
optional original Grok state. Like the existing Dot encoding this is **not
encryption**. Treat the whole value as private conversation data. This form
survives a client retaining only `type` and `encrypted_content`; after a worker
restart it needs no lookup. Dot uses the readable history only. When replaying
on Grok, Sub2API restores the native state instead of sending the wrapper to xAI.

Deploy the gateway and bundled worker from the same revision. Native provider
items are not rewritten at issuance. An older item with readable `summary`,
`content` or `text` can still be used as-is. If only an unmarked native token
survives, the gateway cannot manufacture its missing text. It skips the unreadable
checkpoint when other usable input exists; resend full history to restore earlier facts. A Grok result with no
portable summary stays native. Do not paste tokens into logs or bug reports;
the endpoint, serving account ID, presence of the two known prefixes (yes/no),
and presence of readable fields are sufficient first diagnostics.

An embedded Dot compact result also returns the same public handoff in
`summary[].text`; clients may keep either this field or `encrypted_content`.
If a legacy client sends both a partial checkpoint and its complete copy
in one request, the worker can recover the partial copy using the exact
original provider value. For an empty lifecycle placeholder it requires a
unique completed copy with the same ID. Distinct checkpoints are not
interchangeable, and conflicting copies are not guessed. This lookup is
per request, does not retain chat data, and never changes the selected account.

The older DeepSeek adapter sometimes placed the *literal* model-generated
text directly in the wire field. Its own complete `<summary>` document with
the numbered “Primary Request and Intent” and “Key Technical Concepts” headers
is recognized as readable without another copy. This does not apply to bare
unmarked prose or provider encryption.

## HTTP response-ID continuation

An enabled Dot OAuth account can continue an HTTP /v1/responses request using
previous_response_id while its embedded worker still has that exact scoped
response-to-thread chain. The gateway keeps response ownership, group/user
authorization and account availability checks; native (non-Dot) OAuth does not
gain this capability. No account busy flag or native fallback is required.

The worker's chains and pending tool state are memory-only. After a restart,
an unknown/expired response ID with only new input returns
previous_response_not_found; resend the complete original history without the
pointer, after checking that earlier tool-result delivery has finished. A new
user question alone is not evidence that old history has been recovered.

## Tool-result delivery and completion latency

The worker starts the Attach subscription before a new turn or tool-result
delivery, without waiting for its response headers before AddUserMessage or
RespondServerRequest. A buffering subscription must not block the very RPC
that produces its next event. Accepted or uncertain deliveries are not replayed
on a fresh thread just because subscription setup fails.

Command stdout (including "Process exited with code 0") is conversation data,
not a turn-completion signal. The worker still uses the protocol's terminal
event; on completion it aborts the subscription instead of waiting for EOF.
Client-side process polling and real upstream generation time remain separate.

## Diagnosing an unreadable compaction item

Missing-summary errors include a numeric input path and fixed categories only:
wire=empty/unrecognized/dot_v1/sub2api_v1/invalid_type, readable-field presence,
and whether a same-request copy is missing, incomplete, conflicting, or mismatched.
No item IDs, ciphertext, summaries or request content are included. The client
also receives error.param; gateways using only the message still retain the marker.
A category of unrecognized is not proof of encryption or which provider issued it.

A uniquely matching completed summary/content-only item in the SAME request
can now recover an empty lifecycle placeholder by ID. It cannot identify a
nonempty opaque blob. Conflicting copies are not guessed; missing representations are skipped when
other usable conversation input exists. Corrupt recognized carriers still fail before Dot RPC. A nonempty new question is not a replacement
for missing earlier history. This fixes a reproduced parsing gap; without the
failing request shape and deployed revision it does not establish the cause of
an individual operations-dashboard screenshot.


## Missing-summary continuation policy

Missing summaries and empty/unknown-provider checkpoint projections are optional
metadata for a request that contains usable messages, a readable summary, or tool
results. The bridge first attempts local decoding and matching copies, then
skips only the unreadable checkpoint/part. It sends the remaining conversation
and tool results in order without inserting warnings, placeholders, context-gap
instructions or synthetic assistant turns. It does not decode an unknown blob
into invented text. This is best-effort continuation, not recovery of discarded
history.

No new switch or busy flag is needed; the same selected Dot account is used.
Input consisting solely of an unusable checkpoint does not generate a fake task.
Malformed tagged encodings, resource limits, privileged roles, authorization and
uncertain tool-delivery safeguards remain. A missing checkpoint cannot authorize
fresh replay of an unavailable previous_response_id; that pointer is preserved.
No cache-hit token counts are fabricated.

## Historical agent-owner refusals

This branch defaults gateway.openai_legacy_compatibility_mode to true in startup
configuration and all Compose templates. Normal selection no longer consults the
strict encrypted-agent recovery ownership records. It does not disable key/user/
group authorization, model/availability/credit/concurrency checks or real upstream
errors. Existing explicit false environment/YAML overrides still restore strict
mode: remove the override or set GATEWAY_OPENAI_LEGACY_COMPATIBILITY_MODE=true and
recreate the existing deployment containers. No running deployment is changed by
a Git push alone. Provider-side response pointers remain scoped; compatibility
cannot recover missing server history or guarantee upstream acceptance.

### Dot diagnostics and continuations

Account connection tests can recheck an active Dot account during a scheduler pause or cooldown. The probe scope does not enable normal traffic or change saved account state; disabled/expired accounts, cost holds, group checks and required proxy policies still apply. Dot does not require native Codex harvest tickets.

Completed text-only Responses history is retained within the existing account/API-key/session scope (4 MiB per response, 16 MiB total, in memory). If its ephemeral thread is gone, the bridge sends the retained history and the new input to a fresh thread. Tool-result deliveries are not replayed from this text cache. A worker restart or an evicted/oversized history still requires the caller to send full history.

New turns use StartIfIdle; transient submission retries reuse the same message ID. A truncated Attach stream is an error, not a completed response. Genuine upstream capacity failures remain visible as 503 errors with their capacity details.
