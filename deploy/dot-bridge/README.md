# Dot Cloud account routing

Use a regular OpenAI OAuth account. In **Accounts**, edit the account and enable **Use Dot Cloud bridge**. The setting defaults to off. Downstream API keys keep using their existing Sub2API groups and account selection.

Configure the account's model mapping to send `claude-opus-5-5` to `gpt-6.1-sol`. The HTTP `/v1/messages` endpoint converts the complete request to Responses and sends it to Dot. JSON and SSE replies are translated to Anthropic format. The sidecar uses the account's access token and proxy, and follows the upstream workspace sandbox and approval policy.

## Compose deployment

Build the Sub2API image from this branch at the repository root.

```sh
docker build -t sub2api:dot-cloud .
cd deploy
```

Set `SUB2API_IMAGE=sub2api:dot-cloud` and `DOT_BRIDGE_INTERNAL_TOKEN` in `deploy/.env`. Generate a private shared token with `openssl rand -hex 32`.

```sh
docker compose -f docker-compose.local.yml --profile dot-bridge up -d --build
```

For named volumes, use `docker-compose.yml`. Both files connect the sidecar to the Sub2API network without publishing a host port. For an independently deployed sidecar, set `GATEWAY_OPENAI_DOT_BRIDGE_URL` and `GATEWAY_OPENAI_DOT_BRIDGE_TOKEN` on the Sub2API server and `DOT_BRIDGE_INTERNAL_TOKEN` to the matching value on the sidecar. Use a private network or TLS for that hop because it carries OAuth credentials.

The switch covers HTTP Messages, Chat Completions and Responses. The dedicated `/v1/responses/compact` endpoint and Responses WebSocket ingress require a different account. Dot continuation and pending tool state live in sidecar memory. After a restart, send complete conversation history to reestablish context.
