# Dot Cloud account routing

In **Accounts**, edit a regular OpenAI OAuth account and enable **Use Dot Cloud bridge**. The switch defaults to off. Downstream API keys use their existing groups and account selection. To use a Claude model alias, configure the account's model mapping, for example `claude-opus-5-5` to `gpt-6.1-sol`.

## Docker deployment

Use the Sub2API image built from this branch. The Docker image bundles the Dot worker, which Sub2API starts on the first Dot request. Communication uses a private Unix socket. The worker uses the selected account's OAuth token and proxy to reach Dot Cloud. The account switch is the only Dot-specific setting required after deploying the image.

To build from source, run `docker build -t sub2api:dot-cloud .` from the repository root. For the existing Compose deployment, set `SUB2API_IMAGE=sub2api:dot-cloud` in its `.env`, then run `docker compose up -d sub2api` with its existing Compose file and project name. Former sidecar/profile settings can be removed from deployment configuration after the image is updated.

## Verify the bridge

Run **Test Account Connection** for the saved account with a model such as `gpt-6.2-sol`. The worker handles HTTP Messages, Chat Completions, and Responses. The dedicated `/v1/responses/compact` endpoint and Responses WebSocket ingress require a different account. Dot continuation and pending tool state live in worker memory. After a restart, send complete conversation history to reestablish context.
