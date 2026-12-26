-- Automatic dispatch pools are account-wide. Keep the legacy group column for
-- old rows, but allow new and migrated pools to use NULL as the global scope.
ALTER TABLE ai_ops_auto_dispatch_policies
    ALTER COLUMN group_id DROP NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS ai_ops_auto_dispatch_policies_global_pool_name_uidx
    ON ai_ops_auto_dispatch_policies (model, pool_name)
    WHERE group_id IS NULL;
