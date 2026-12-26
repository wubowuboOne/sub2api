CREATE TABLE IF NOT EXISTS ai_ops_auto_dispatch_policies (
 id BIGSERIAL PRIMARY KEY,
 group_id BIGINT NOT NULL REFERENCES groups(id),
 model TEXT NOT NULL,
 revision BIGINT NOT NULL DEFAULT 1,
 config JSONB NOT NULL,
 actor_id BIGINT NOT NULL,
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 UNIQUE(group_id,model)
);

CREATE TABLE IF NOT EXISTS ai_ops_auto_dispatch_states (
 policy_id BIGINT PRIMARY KEY REFERENCES ai_ops_auto_dispatch_policies(id) ON DELETE CASCADE,
 status TEXT NOT NULL,
 data JSONB NOT NULL,
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS ai_ops_auto_dispatch_probes (
 id UUID PRIMARY KEY,
 policy_id BIGINT NOT NULL REFERENCES ai_ops_auto_dispatch_policies(id) ON DELETE CASCADE,
 policy_revision BIGINT NOT NULL,
 account_id BIGINT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('reserved','passed','failed','unknown')),
 first_token_ms BIGINT,
 created_at TIMESTAMPTZ NOT NULL,
 finished_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS ai_ops_auto_dispatch_probes_recent_idx
 ON ai_ops_auto_dispatch_probes(policy_id,policy_revision,account_id,created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS ai_ops_auto_dispatch_probes_one_reserved_idx
 ON ai_ops_auto_dispatch_probes(policy_id) WHERE status='reserved';
