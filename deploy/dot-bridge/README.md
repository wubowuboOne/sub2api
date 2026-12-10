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

If an older client saved only an empty item, use the completed item from that turn or resend the original history without the empty item. If another provider created the item, Dot can use a readable `summary`, `content`, or `text`; with ciphertext alone, continue with the original provider or provide full history. Retrying the opaque item on `/compact` will not recover missing text.

This is lossy, model-generated text summarization, NOT native OpenAI encrypted reasoning compaction. The encrypted_content wire field carries a provider-specific dot-summary-v1 portable summary encoding (base64url, NOT encryption). It can be replayed through this bridge after restart without a cache; it is not portable to official OpenAI or other providers. Treat it as sensitive conversation data. Foreign opaque compaction without readable summary is rejected, never silently dropped. Requests over 500000 serialized UTF-8 history bytes are rejected instead of silently truncated. Images/audio are not interpreted by this text summary. Recheck critical facts after compaction.
