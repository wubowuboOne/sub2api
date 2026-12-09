# Dot Cloud account routing

Use a regular OpenAI OAuth account. In **Accounts**, edit the account and enable **Use Dot Cloud bridge**. The setting defaults to off. Downstream API keys keep using their existing Sub2API groups and account selection.

Configure the account's model mapping to send `claude-opus-5-5` to `gpt-6.1-sol`. The HTTP `/v1/messages` endpoint converts the complete request to Responses and sends it to Dot. JSON and SSE replies are translated to Anthropic format. The sidecar uses the account's access token and proxy, and follows the upstream workspace sandbox and approval policy.

## Compose deployment

Build the Sub2API image from this branch at the repository root.

```sh
docker build -t sub2api:dot-cloud .
cd deploy
```

Set `SUB2API_IMAGE=sub2api:dot-cloud` in `deploy/.env` and start the `dot-bridge` profile. The bridge is available to Sub2API at `http://dot-bridge:14326` on its dedicated Docker network. Each request uses the selected account’s OpenAI OAuth access token.

```sh
docker compose -f docker-compose.local.yml --profile dot-bridge up -d --build
```

For named volumes, use `docker-compose.yml`. Both Compose files keep the bridge port unpublished. If you deploy the bridge separately, set `GATEWAY_OPENAI_DOT_BRIDGE_URL` on Sub2API and restrict the bridge listener to Sub2API’s private network. Use TLS between hosts because the requests carry OAuth credentials.

## Verify the bridge

Open **Test Account Connection** for the saved account, select a model such as `gpt-6.2-sol`, and run the default request. Text output and a completed test verify that the OAuth account can reach Dot Cloud with the selected model. The bridge exposes `GET /healthz` on its internal port for process checks.

The switch covers HTTP Messages, Chat Completions and Responses. The dedicated `/v1/responses/compact` endpoint and Responses WebSocket ingress require a different account. Dot continuation and pending tool state live in sidecar memory. After a restart, send complete conversation history to reestablish context.
