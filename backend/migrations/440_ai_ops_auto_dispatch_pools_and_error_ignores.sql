-- Keep already-created single-pool installations compatible while allowing
-- multiple named pools in the same group/model scope.
ALTER TABLE ai_ops_auto_dispatch_policies
    ADD COLUMN IF NOT EXISTS pool_name TEXT NOT NULL DEFAULT '';

ALTER TABLE ai_ops_auto_dispatch_policies
    DROP CONSTRAINT IF EXISTS ai_ops_auto_dispatch_policies_group_id_model_key;

UPDATE ai_ops_auto_dispatch_policies
SET pool_name = COALESCE(NULLIF(BTRIM(config->>'name'), ''), 'Pool ' || id::text)
WHERE BTRIM(pool_name) = '';

UPDATE ai_ops_auto_dispatch_policies
SET config = jsonb_set(config, '{name}', to_jsonb(pool_name), true)
WHERE COALESCE(NULLIF(BTRIM(config->>'name'), ''), '') <> pool_name;

CREATE UNIQUE INDEX IF NOT EXISTS ai_ops_auto_dispatch_policies_scope_pool_name_uidx
    ON ai_ops_auto_dispatch_policies (group_id, model, pool_name);
