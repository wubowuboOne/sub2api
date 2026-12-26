package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

func (r *accountRepository) ListAIOpsAutoDispatch(ctx context.Context) ([]service.AIOpsAutoDispatchSnapshot, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT id,revision,config FROM ai_ops_auto_dispatch_policies ORDER BY id LIMIT 21`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type listedPolicy struct {
		id, revision int64
		config       []byte
	}
	policies := make([]listedPolicy, 0)
	for rows.Next() {
		var p listedPolicy
		if err = rows.Scan(&p.id, &p.revision, &p.config); err != nil {
			return nil, err
		}
		policies = append(policies, p)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if len(policies) > 20 {
		return nil, service.ErrAIOpsBlocked
	}
	out := make([]service.AIOpsAutoDispatchSnapshot, 0, len(policies))
	for _, listed := range policies {
		var p service.AIOpsAutoDispatchPolicy
		if json.Unmarshal(listed.config, &p) != nil || !p.Valid() || p.ID != listed.id || p.Revision != listed.revision {
			return nil, service.ErrAIOpsUnavailable
		}
		v := service.AIOpsAutoDispatchSnapshot{Policy: p, State: service.AIOpsAutoDispatchState{Status: "disabled", History: []service.AIOpsAutoDispatchHistory{}}, Probes: []service.AIOpsAutoDispatchProbe{}}
		var stateRaw []byte
		stateRows, e := r.sql.QueryContext(ctx, `SELECT data FROM ai_ops_auto_dispatch_states WHERE policy_id=$1`, p.ID)
		if e != nil {
			return nil, e
		}
		hasState := stateRows.Next()
		if hasState {
			e = stateRows.Scan(&stateRaw)
		}
		if e == nil {
			e = stateRows.Err()
		}
		_ = stateRows.Close()
		if e != nil {
			return nil, e
		}
		if hasState && json.Unmarshal(stateRaw, &v.State) != nil {
			return nil, service.ErrAIOpsUnavailable
		}
		probes, e := r.sql.QueryContext(ctx, `SELECT id::text,policy_id,account_id,status,first_token_ms,created_at,finished_at FROM ai_ops_auto_dispatch_probes WHERE policy_id=$1 ORDER BY created_at DESC LIMIT 20`, p.ID)
		if e != nil {
			return nil, e
		}
		for probes.Next() {
			var probe service.AIOpsAutoDispatchProbe
			if e = probes.Scan(&probe.ID, &probe.PolicyID, &probe.AccountID, &probe.Status, &probe.FirstToken, &probe.CreatedAt, &probe.FinishedAt); e != nil {
				_ = probes.Close()
				return nil, e
			}
			v.Probes = append(v.Probes, probe)
		}
		e = probes.Err()
		_ = probes.Close()
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *accountRepository) SaveAIOpsAutoDispatch(ctx context.Context, p service.AIOpsAutoDispatchPolicy, actor int64) (service.AIOpsAutoDispatchPolicy, error) {
	if !p.Valid() {
		return p, service.ErrAIOpsBlocked
	}
	tx, err := r.aiOpsTx(ctx)
	if err != nil {
		return p, err
	}
	defer func() { _ = tx.Rollback() }()
	if p.ID == 0 {
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_ops_auto_dispatch_policies`).Scan(&count); err != nil {
			return p, err
		}
		if count >= 20 || p.Revision != 0 {
			return p, service.ErrAIOpsBlocked
		}
	} else {
		var revision int64
		var raw []byte
		if err = tx.QueryRowContext(ctx, `SELECT revision,config FROM ai_ops_auto_dispatch_policies WHERE id=$1 FOR UPDATE`, p.ID).Scan(&revision, &raw); err != nil {
			return p, err
		}
		if revision != p.Revision {
			return p, service.ErrAIOpsConflict
		}
		var previous service.AIOpsAutoDispatchPolicy
		if json.Unmarshal(raw, &previous) != nil || previous.GroupID != p.GroupID || previous.Model != p.Model {
			return p, service.ErrAIOpsConflict
		}
		var stateRaw []byte
		state, e := loadAutoDispatchState(ctx, tx, p.ID, &stateRaw)
		if e != nil {
			return p, e
		}
		if state.FailoverAt != nil {
			if p.Mode != "disabled" || !sameAutoDispatchAccounts(previous, p) {
				return p, service.ErrAIOpsBlocked
			}
		}
	}
	var duplicateName bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ai_ops_auto_dispatch_policies WHERE group_id=$1 AND model=$2 AND pool_name=$3 AND id<>$4)`, p.GroupID, p.Model, p.Name, p.ID).Scan(&duplicateName); err != nil {
		return p, err
	}
	if duplicateName {
		return p, service.ErrAIOpsConflict
	}
	if p.Mode == "automatic" {
		if unsupported, e := aiOpsRegionalUnsupported(ctx, tx); e != nil {
			return p, e
		} else if unsupported {
			return p, service.ErrAIOpsBlocked
		}
		candidates, e := autoDispatchCandidates(ctx, tx, p)
		if e != nil {
			return p, e
		}
		primaryOK := false
		backupOK := map[int64]bool{}
		for _, candidate := range candidates {
			if candidate.ID == p.Primary.AccountID && candidate.Revision == p.Primary.Revision && candidate.ConfigEligible && candidate.Type == service.AccountTypeAPIKey && len(candidate.GroupIDs) == 1 {
				primaryOK = true
			}
			for _, backup := range p.Backups {
				if candidate.ID == backup.AccountID && candidate.Revision == backup.Revision && candidate.BackupEligible && candidate.Type == service.AccountTypeAPIKey && len(candidate.GroupIDs) == 1 {
					backupOK[backup.AccountID] = true
				}
			}
		}
		if !primaryOK || len(backupOK) != len(p.Backups) {
			return p, service.ErrAIOpsBlocked
		}
		conflicts, e := autoDispatchAccountsInUse(ctx, tx, p)
		if e != nil {
			return p, e
		}
		if conflicts {
			return p, service.ErrAIOpsBlocked
		}
	}
	p.Revision++
	if p.ID == 0 {
		err = tx.QueryRowContext(ctx, `INSERT INTO ai_ops_auto_dispatch_policies(group_id,model,pool_name,revision,config,actor_id) VALUES($1,$2,$3,$4,'{}',$5) RETURNING id`, p.GroupID, p.Model, p.Name, p.Revision, actor).Scan(&p.ID)
		if err != nil {
			return p, autoDispatchPoolWriteError(err)
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE ai_ops_auto_dispatch_policies SET pool_name=$1,revision=$2,config=$3,actor_id=$4,updated_at=NOW() WHERE id=$5`, p.Name, p.Revision, string(raw), actor, p.ID); err != nil {
		return p, autoDispatchPoolWriteError(err)
	}
	state, e := loadAutoDispatchState(ctx, tx, p.ID, nil)
	if e != nil {
		return p, e
	}
	if p.Mode == "automatic" && state.Status != "failover_active" {
		state.Status = "ready"
		state.History = appendDispatchHistory(state.History, service.AIOpsAutoDispatchHistory{At: time.Now().UTC(), Kind: "policy_enabled", Detail: "automatic dispatch enabled"})
	}
	stateRaw, err := json.Marshal(state)
	if err != nil {
		return p, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO ai_ops_auto_dispatch_states(policy_id,status,data) VALUES($1,$2,$3) ON CONFLICT(policy_id) DO UPDATE SET status=EXCLUDED.status,data=EXCLUDED.data,updated_at=NOW()`, p.ID, state.Status, string(stateRaw))
	if err != nil {
		return p, err
	}
	return p, tx.Commit()
}

func autoDispatchPoolWriteError(err error) error {
	var pgErr *pq.Error
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.Constraint == "ai_ops_auto_dispatch_policies_scope_pool_name_uidx" {
		return service.ErrAIOpsConflict
	}
	return err
}

func autoDispatchAccountsInUse(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.config FROM ai_ops_auto_dispatch_policies p WHERE p.id<>$1 AND (
	 p.config->>'mode'='automatic' OR EXISTS(SELECT 1 FROM ai_ops_auto_dispatch_states s WHERE s.policy_id=p.id AND s.data->>'failover_at' IS NOT NULL))`, p.ID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	selected := map[int64]bool{p.Primary.AccountID: true}
	for _, backup := range p.Backups {
		selected[backup.AccountID] = true
	}
	for rows.Next() {
		var raw []byte
		var other service.AIOpsAutoDispatchPolicy
		if err = rows.Scan(&raw); err != nil {
			return false, err
		}
		if json.Unmarshal(raw, &other) != nil || !other.Valid() {
			return false, service.ErrAIOpsUnavailable
		}
		if selected[other.Primary.AccountID] {
			return true, nil
		}
		for _, backup := range other.Backups {
			if selected[backup.AccountID] {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func sameAutoDispatchAccounts(a, b service.AIOpsAutoDispatchPolicy) bool {
	if a.Primary.AccountID != b.Primary.AccountID || a.Primary.Revision != b.Primary.Revision || len(a.Backups) != len(b.Backups) {
		return false
	}
	for i := range a.Backups {
		if a.Backups[i] != b.Backups[i] {
			return false
		}
	}
	return true
}

func autoDispatchCandidates(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy) ([]service.AIOpsCandidate, error) {
	var platform, status string
	var raw []byte
	var messages bool
	if err := tx.QueryRowContext(ctx, `SELECT platform,status,COALESCE(model_allowlist,'{}'),allow_messages_dispatch FROM groups WHERE id=$1 AND deleted_at IS NULL FOR SHARE`, p.GroupID).Scan(&platform, &status, &raw, &messages); err != nil {
		return nil, err
	}
	var models service.GroupModelAllowlist
	if json.Unmarshal(raw, &models) != nil {
		return nil, service.ErrAIOpsUnavailable
	}
	if platform != service.PlatformOpenAI || status != "active" || messages || !models.Allows(p.Model) {
		return nil, service.ErrAIOpsBlocked
	}
	return readAIOpsFoundationCandidates(ctx, tx, service.AIOpsScope{GroupID: p.GroupID, Model: p.Model}, platform, true, true, "")
}

func (r *accountRepository) AIOpsAutoDispatchTick(ctx context.Context, writeEnabled, probeAvailable bool) ([]service.AIOpsAutoDispatchProbeJob, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT id,revision,config FROM ai_ops_auto_dispatch_policies ORDER BY id LIMIT 21`)
	if err != nil {
		return nil, err
	}
	type item struct {
		id, revision int64
		config       []byte
	}
	items := make([]item, 0)
	for rows.Next() {
		var v item
		if err = rows.Scan(&v.id, &v.revision, &v.config); err != nil {
			_ = rows.Close()
			return nil, err
		}
		items = append(items, v)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if len(items) > 20 {
		return nil, service.ErrAIOpsBlocked
	}
	if len(items) > 0 {
		offset := int(time.Now().Unix()/15) % len(items)
		items = append(items[offset:], items[:offset]...)
	}
	var jobs []service.AIOpsAutoDispatchProbeJob
	var lastErr error
	for _, item := range items {
		if ctx.Err() != nil {
			return jobs, ctx.Err()
		}
		var p service.AIOpsAutoDispatchPolicy
		if json.Unmarshal(item.config, &p) != nil || !p.Valid() {
			lastErr = service.ErrAIOpsUnavailable
			continue
		}
		probe, err := r.aiOpsAutoDispatchPolicyTick(ctx, p, writeEnabled, probeAvailable)
		if err != nil {
			lastErr = err
			continue
		}
		if probe != nil {
			jobs = append(jobs, *probe)
		}
	}
	return jobs, lastErr
}

func (r *accountRepository) aiOpsAutoDispatchPolicyTick(ctx context.Context, p service.AIOpsAutoDispatchPolicy, writeEnabled, probeAvailable bool) (*service.AIOpsAutoDispatchProbeJob, error) {
	now := time.Now().UTC()
	tx, err := r.aiOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var revision int64
	if err = tx.QueryRowContext(ctx, `SELECT revision FROM ai_ops_auto_dispatch_policies WHERE id=$1 FOR UPDATE`, p.ID).Scan(&revision); err != nil {
		return nil, err
	}
	if revision != p.Revision {
		return nil, nil
	}
	state, err := loadAutoDispatchState(ctx, tx, p.ID, nil)
	if err != nil {
		return nil, err
	}
	var changed []int64
	var job *service.AIOpsAutoDispatchProbeJob
	if p.Mode == "disabled" {
		if state.FailoverAt != nil {
			if !writeEnabled {
				state.Status = "execution_disabled"
			} else if changed, err = restoreAutoDispatch(ctx, tx, p, &state, now, "policy_disabled"); err != nil {
				return nil, err
			}
		} else {
			state.Status = "disabled"
		}
		if state.ProbeLeaseID != "" {
			_, _ = tx.ExecContext(ctx, `UPDATE ai_ops_auto_dispatch_probes SET status='unknown',finished_at=$2 WHERE id=$1 AND status='reserved'`, state.ProbeLeaseID, now)
			state.ProbeLeaseID = ""
			state.ProbeLeaseUntil = nil
		}
		if err = storeAutoDispatchState(ctx, tx, p.ID, state); err != nil {
			return nil, err
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		for _, id := range changed {
			r.syncSchedulerAccountSnapshot(ctx, id)
		}
		return nil, nil
	}
	if state.Status == "manual_intervention" {
		if err = storeAutoDispatchState(ctx, tx, p.ID, state); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	if state.Status == "" || state.Status == "disabled" || state.Status == "recovered" {
		state.Status = "ready"
	}
	isFailover := state.FailoverAt != nil && state.PrimaryRevision > 0
	accountID := p.Primary.AccountID
	if state.ActiveBackupID > 0 {
		accountID = state.ActiveBackupID
	}
	if !isFailover || state.ActiveBackupID > 0 {
		requests, failures, err := autoDispatchRequestStats(ctx, tx, accountID, now.Add(-time.Duration(p.WindowMinutes)*time.Minute), now, p.IgnoredErrorCategories)
		if err != nil {
			return nil, err
		}
		state.Requests, state.Errors, state.ObservedAt, state.MeasuredAccountID = requests, failures, now, accountID
		state.ErrorRate = 0
		if requests > 0 {
			state.ErrorRate = float64(failures) * 100 / float64(requests)
		}
	}
	if !isFailover {
		if state.Requests >= int64(p.MinSamples) && state.ErrorRate >= float64(p.ErrorRatePercent) {
			if !writeEnabled {
				state.Status = "threshold_reached_execution_disabled"
			} else if state.Status != "failover_active" {
				changed, err = activateAutoDispatchBackup(ctx, tx, p, &state, now)
				if err != nil {
					return nil, err
				}
			}
		}
	} else {
		if !autoDispatchAccountsStillOwned(ctx, tx, p, state) {
			state.Status = "manual_intervention"
			state.History = appendDispatchHistory(state.History, service.AIOpsAutoDispatchHistory{At: now, Kind: "ownership_conflict", Detail: "account state changed outside automatic dispatch"})
		} else if state.ActiveBackupID > 0 && state.Status != "backup_exhausted" && state.Requests >= int64(p.MinSamples) && state.ErrorRate >= float64(p.ErrorRatePercent) && writeEnabled {
			global, policyErr := readAIOpsPolicy(ctx, tx)
			if policyErr != nil {
				return nil, policyErr
			}
			if global.Halted {
				state.Status = "global_halt"
			} else {
				changed, err = rotateAutoDispatchBackup(ctx, tx, p, &state, now)
				if err != nil {
					return nil, err
				}
			}
		}
		if state.Status != "manual_intervention" {
			if err = updateAutoDispatchRecoveryStats(ctx, tx, p, &state); err != nil {
				return nil, err
			}
			if writeEnabled && autoDispatchRecovered(p, state) {
				restored, restoreErr := restoreAutoDispatch(ctx, tx, p, &state, now, "primary_recovered")
				if restoreErr != nil {
					return nil, restoreErr
				}
				changed = append(changed, restored...)
			} else if writeEnabled && probeAvailable && state.Status != "global_halt" && autoDispatchProbeDue(state, now) {
				job, err = reserveAutoDispatchProbe(ctx, tx, p, &state, now)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if err = storeAutoDispatchState(ctx, tx, p.ID, state); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	for _, id := range changed {
		r.syncSchedulerAccountSnapshot(ctx, id)
	}
	return job, nil
}

// Error-rate samples are account-wide: group/model remain policy inputs only
// for account eligibility and recovery probes. Keep the CASE taxonomy in sync
// with channelMonitorV2ErrorAggregationSQL so log-ignore selections match the
// categories operators see in Channel Monitor V2.
func autoDispatchRequestStats(ctx context.Context, tx *sql.Tx, accountID int64, start, end time.Time, ignoredCategories []string) (int64, int64, error) {
	var total, failures int64
	err := tx.QueryRowContext(ctx, `WITH usage_requests AS (
 SELECT COALESCE(api_key_id,0) AS key_id,
        COALESCE(NULLIF(regexp_replace(COALESCE(request_id,''),'^client:',''),''),'usage:'||id::text) AS request_key,
        true AS succeeded
 FROM usage_logs
 WHERE account_id=$1 AND created_at>=$2 AND created_at<$3
), error_source AS (
 SELECT e.*,
        lower(CONCAT_WS(' ',e.error_type,e.error_source,e.error_message,e.upstream_error_message,e.upstream_error_detail,e.error_body)) AS error_text
 FROM ops_error_logs e
 WHERE e.account_id=$1 AND NOT COALESCE(e.is_count_tokens,false) AND e.created_at>=$2 AND e.created_at<$3
   AND (COALESCE(e.status_code,0)>=400 OR e.error_type IN ('cyber_policy','transport_error'))
), error_categories AS (
 SELECT e.api_key_id,
        COALESCE(NULLIF(regexp_replace(COALESCE(e.client_request_id,''),'^client:',''),''),NULLIF(regexp_replace(COALESCE(e.request_id,''),'^client:',''),''),'error:'||e.id::text) AS request_key,
        CASE
          WHEN e.error_type='cyber_policy' OR e.error_text LIKE ANY(ARRAY['%content policy%','%content_policy%','%safety policy%','%moderation%','%blocked keyword%']) THEN 'content_policy'
          WHEN e.status_code=401 OR e.upstream_status_code=401 OR e.error_text LIKE ANY(ARRAY['%unauthorized%','%invalid api key%','%invalid_api_key%','%authentication%','%api_key_disabled%']) THEN 'authentication'
          WHEN e.error_text LIKE ANY(ARRAY['%context window%','%context length%','%maximum prompt length%','%too many tokens%','%max_tokens%']) THEN 'context_limit'
          WHEN e.error_text LIKE ANY(ARRAY['%failed to deserialize%','%missing required parameter%','%invalid request%','%invalid_request%','%tool_choice%']) THEN 'invalid_request'
          WHEN e.error_text LIKE ANY(ARRAY['%does not support the requested model%','%not supported by any configured account%','%model not supported%','%unsupported model%']) THEN 'model_unsupported'
          WHEN e.error_text LIKE ANY(ARRAY['%group not allowed%','%group_not_allowed%','%group access%']) THEN 'group_access'
          WHEN e.error_text LIKE ANY(ARRAY['%run out of credits%','%insufficient balance%','%insufficient quota%','%subscription%','%quota exceeded%','%billing hard limit%']) THEN 'quota_or_balance'
          WHEN e.error_text LIKE ANY(ARRAY['%no available accounts%','%no healthy account%','%no healthy upstream account%','%failover budget exhausted%','%account pool%']) THEN 'account_pool_unavailable'
          WHEN e.status_code=429 OR e.upstream_status_code=429 OR e.error_text LIKE ANY(ARRAY['%rate limit%','%rate_limit%','%high demand%','%overloaded%','%concurrency limit%','%capacity%']) THEN 'rate_or_capacity'
          WHEN e.status_code IN (408,504) OR e.error_text LIKE ANY(ARRAY['%timeout%','%deadline exceeded%','%error code: 524%','%gateway time-out%','%gateway timeout%']) THEN 'timeout'
          WHEN e.error_text LIKE ANY(ARRAY['%transport%','%stream_read_error%','%connection reset%','%connection refused%','%tls%','%http2%','%missing terminal event%','%unexpected eof%']) THEN 'transport_or_stream'
          WHEN e.status_code=403 OR e.upstream_status_code=403 THEN 'upstream_forbidden'
          WHEN e.status_code=404 OR e.upstream_status_code=404 THEN 'not_found'
          WHEN e.status_code=499 OR e.error_text LIKE ANY(ARRAY['%client cancelled%','%client canceled%','%context canceled%']) THEN 'client_cancelled'
          WHEN e.upstream_status_code>=500 OR (e.error_owner='provider' AND e.status_code>=500) THEN 'upstream_5xx'
          WHEN e.status_code>=500 OR e.error_type='internal' OR e.error_owner='system' THEN 'internal'
          ELSE 'other'
        END AS category
 FROM error_source e
), requests AS (
 SELECT key_id,request_key,succeeded FROM usage_requests
 UNION ALL
 SELECT COALESCE(api_key_id,0),request_key,(category=ANY($4::text[])) AS succeeded FROM error_categories
), dedup AS (
 SELECT DISTINCT ON(key_id,request_key) key_id,request_key,succeeded
 FROM requests ORDER BY key_id,request_key,succeeded DESC
)
SELECT COUNT(*),COUNT(*) FILTER(WHERE NOT succeeded) FROM dedup`, accountID, start, end, pq.Array(ignoredCategories)).Scan(&total, &failures)
	return total, failures, err
}

func activateAutoDispatchBackup(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy, state *service.AIOpsAutoDispatchState, now time.Time) ([]int64, error) {
	global, err := readAIOpsPolicy(ctx, tx)
	if err != nil {
		return nil, err
	}
	if global.Halted {
		state.Status = "global_halt"
		return nil, nil
	}
	if unsupported, e := aiOpsRegionalUnsupported(ctx, tx); e != nil {
		return nil, e
	} else if unsupported {
		state.Status = "unsupported_topology"
		return nil, nil
	}
	if p.Primary.Revision <= 0 || len(p.Backups) == 0 {
		state.Status = "configuration_conflict"
		return nil, nil
	}
	backup := p.Backups[0]
	// Keep the primary schedulable until the replacement account has been
	// enabled successfully. A later error rolls back both changes together.
	backupRevision, err := setAutoDispatchSchedulable(ctx, tx, backup.AccountID, backup.Revision, true)
	if err != nil {
		return nil, err
	}
	primaryRevision, err := setAutoDispatchSchedulable(ctx, tx, p.Primary.AccountID, p.Primary.Revision, false)
	if err != nil {
		return nil, err
	}
	// One replacement event rebuilds the group from committed DB state.
	// Without a separate disable event, the old cached route stays available
	// if publishing or rebuilding the replacement fails.
	if err = enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &backup.AccountID, nil, nil); err != nil {
		return nil, err
	}
	state.Status = "failover_active"
	state.ActiveBackupID = backup.AccountID
	state.ActiveBackupIndex = 0
	state.PrimaryRevision = primaryRevision
	state.BackupRevisions = map[int64]int64{backup.AccountID: backupRevision}
	state.FailoverAt = &now
	state.MeasuredAccountID = p.Primary.AccountID
	state.NextProbeAt = &now
	state.History = appendDispatchHistory(state.History,
		service.AIOpsAutoDispatchHistory{At: now, Kind: "failover", AccountID: backup.AccountID, Requests: state.Requests, Errors: state.Errors, ErrorRate: state.ErrorRate, Detail: "first backup enabled before primary paused"})
	return []int64{backup.AccountID}, nil
}

func rotateAutoDispatchBackup(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy, state *service.AIOpsAutoDispatchState, now time.Time) ([]int64, error) {
	current := state.ActiveBackupID
	nextIndex := state.ActiveBackupIndex + 1
	if nextIndex >= len(p.Backups) {
		// Do not strand the group with no schedulable account. Keep serving from
		// the last backup until primary recovery probes pass and restore it.
		state.ActiveBackupIndex = len(p.Backups)
		state.Status = "backup_exhausted"
		state.History = appendDispatchHistory(state.History, service.AIOpsAutoDispatchHistory{At: now, Kind: "backup_exhausted", AccountID: current, Requests: state.Requests, Errors: state.Errors, ErrorRate: state.ErrorRate, Detail: "all backups reached the threshold; last backup remains enabled until primary recovery"})
		return nil, nil
	}

	next := p.Backups[nextIndex]
	// Promote the next account first. The replacement event rebuilds the whole
	// group; if that publication fails, the current cached route remains usable.
	nextRevision, err := setAutoDispatchSchedulable(ctx, tx, next.AccountID, next.Revision, true)
	if err != nil {
		return nil, err
	}
	currentRevision := state.BackupRevisions[current]
	currentNext, err := setAutoDispatchSchedulable(ctx, tx, current, currentRevision, false)
	if err != nil {
		return nil, err
	}
	if err = enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &next.AccountID, nil, nil); err != nil {
		return nil, err
	}
	state.BackupRevisions[current] = currentNext
	state.ActiveBackupID, state.ActiveBackupIndex = next.AccountID, nextIndex
	state.BackupRevisions[next.AccountID] = nextRevision
	state.Requests, state.Errors, state.ErrorRate, state.MeasuredAccountID = 0, 0, 0, next.AccountID
	state.Status = "failover_active"
	state.History = appendDispatchHistory(state.History, service.AIOpsAutoDispatchHistory{At: now, Kind: "backup_rotated", AccountID: next.AccountID, Requests: state.Requests, Errors: state.Errors, ErrorRate: state.ErrorRate, Detail: "next backup enabled before current backup paused"})
	return []int64{next.AccountID}, nil
}

func restoreAutoDispatch(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy, state *service.AIOpsAutoDispatchState, now time.Time, reason string) ([]int64, error) {
	primaryRevision, err := setAutoDispatchSchedulable(ctx, tx, p.Primary.AccountID, state.PrimaryRevision, true)
	if err != nil {
		state.Status = "manual_intervention"
		state.History = appendDispatchHistory(state.History, service.AIOpsAutoDispatchHistory{At: now, Kind: "restore_conflict", Detail: "primary account changed outside automatic dispatch"})
		return nil, nil
	}
	changed := []int64{p.Primary.AccountID}
	if state.ActiveBackupID > 0 {
		backupRevision, err := setAutoDispatchSchedulable(ctx, tx, state.ActiveBackupID, state.BackupRevisions[state.ActiveBackupID], false)
		if err != nil {
			return nil, err
		}
		state.BackupRevisions[state.ActiveBackupID] = backupRevision
	}
	// Publishing the restored primary rebuilds the entire group from committed DB state.
	// Keep the backup snapshot available until that group rebuild succeeds.
	if err = enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &p.Primary.AccountID, nil, nil); err != nil {
		return nil, err
	}
	state.Status = "recovered"
	state.ActiveBackupID = 0
	state.ActiveBackupIndex = 0
	state.PrimaryRevision = primaryRevision
	state.FailoverAt = nil
	state.NextProbeAt = nil
	state.ProbeLeaseID = ""
	state.ProbeLeaseUntil = nil
	state.History = appendDispatchHistory(state.History, service.AIOpsAutoDispatchHistory{At: now, Kind: "restored", AccountID: p.Primary.AccountID, Detail: reason})
	return changed, nil
}

func setAutoDispatchSchedulable(ctx context.Context, tx *sql.Tx, accountID, expected int64, enabled bool) (int64, error) {
	var next int64
	err := tx.QueryRowContext(ctx, `UPDATE accounts SET schedulable=$3,updated_at=NOW() WHERE id=$1 AND ai_ops_revision=$2 AND schedulable=$4 AND status='active' AND deleted_at IS NULL RETURNING ai_ops_revision`, accountID, expected, enabled, !enabled).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, service.ErrAIOpsConflict
	}
	return next, err
}

func autoDispatchAccountsStillOwned(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy, state service.AIOpsAutoDispatchState) bool {
	var schedulable bool
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT schedulable,ai_ops_revision FROM accounts WHERE id=$1 AND deleted_at IS NULL`, p.Primary.AccountID).Scan(&schedulable, &revision); err != nil || schedulable || revision != state.PrimaryRevision {
		return false
	}
	if state.ActiveBackupID == 0 {
		return true
	}
	if err := tx.QueryRowContext(ctx, `SELECT schedulable,ai_ops_revision FROM accounts WHERE id=$1 AND deleted_at IS NULL`, state.ActiveBackupID).Scan(&schedulable, &revision); err != nil || !schedulable || revision != state.BackupRevisions[state.ActiveBackupID] {
		return false
	}
	return true
}

func updateAutoDispatchRecoveryStats(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy, state *service.AIOpsAutoDispatchState) error {
	rows, err := tx.QueryContext(ctx, `SELECT status,first_token_ms,created_at FROM ai_ops_auto_dispatch_probes WHERE policy_id=$1 AND policy_revision=$2 AND account_id=$3 AND status IN ('passed','failed') AND ($4::timestamptz IS NULL OR created_at>=$4) ORDER BY created_at DESC LIMIT $5`, p.ID, p.Revision, p.Primary.AccountID, state.FailoverAt, p.RecoveryProbeCount)
	if err != nil {
		return err
	}
	var statuses []string
	var ttfts []int64
	for rows.Next() {
		var status string
		var ttft sql.NullInt64
		var created time.Time
		if err = rows.Scan(&status, &ttft, &created); err != nil {
			_ = rows.Close()
			return err
		}
		statuses = append(statuses, status)
		if state.LastProbeAt == nil || created.After(*state.LastProbeAt) {
			copy := created
			state.LastProbeAt = &copy
		}
		if status == "passed" && ttft.Valid {
			ttfts = append(ttfts, ttft.Int64)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	state.RecentProbeCount = len(statuses)
	state.RecentProbeSuccess = 0
	for _, status := range statuses {
		if status == "passed" {
			state.RecentProbeSuccess++
		}
	}
	state.RecentProbeRate = 0
	state.FirstTokenP95MS = nil
	if len(statuses) > 0 {
		state.RecentProbeRate = float64(state.RecentProbeSuccess) * 100 / float64(len(statuses))
	}
	if len(ttfts) == state.RecentProbeSuccess && len(ttfts) > 0 {
		sort.Slice(ttfts, func(i, j int) bool { return ttfts[i] < ttfts[j] })
		index := int(math.Ceil(float64(len(ttfts))*.95)) - 1
		value := ttfts[index]
		state.FirstTokenP95MS = &value
	}
	return nil
}

func autoDispatchRecovered(p service.AIOpsAutoDispatchPolicy, state service.AIOpsAutoDispatchState) bool {
	return state.RecentProbeCount == p.RecoveryProbeCount &&
		state.RecentProbeRate >= float64(p.RecoverySuccessPercent) &&
		state.FirstTokenP95MS != nil && *state.FirstTokenP95MS <= int64(p.RecoveryFirstTokenP95MS)
}

func autoDispatchProbeDue(state service.AIOpsAutoDispatchState, now time.Time) bool {
	if state.ProbeLeaseID != "" && state.ProbeLeaseUntil != nil && state.ProbeLeaseUntil.After(now) {
		return false
	}
	return state.NextProbeAt == nil || !state.NextProbeAt.After(now)
}

func reserveAutoDispatchProbe(ctx context.Context, tx *sql.Tx, p service.AIOpsAutoDispatchPolicy, state *service.AIOpsAutoDispatchState, now time.Time) (*service.AIOpsAutoDispatchProbeJob, error) {
	if state.ProbeLeaseID != "" {
		_, err := tx.ExecContext(ctx, `UPDATE ai_ops_auto_dispatch_probes SET status='unknown',finished_at=$2 WHERE id=$1 AND status='reserved'`, state.ProbeLeaseID, now)
		if err != nil {
			return nil, err
		}
	}
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO ai_ops_auto_dispatch_probes(id,policy_id,policy_revision,account_id,status,created_at) VALUES($1,$2,$3,$4,'reserved',$5)`, id, p.ID, p.Revision, p.Primary.AccountID, now); err != nil {
		return nil, err
	}
	lease := now.Add(90 * time.Second)
	next := now.Add(time.Duration(p.ProbeIntervalSeconds) * time.Second)
	state.ProbeLeaseID = id
	state.ProbeLeaseUntil = &lease
	state.NextProbeAt = &next
	return &service.AIOpsAutoDispatchProbeJob{ID: id, PolicyID: p.ID, Revision: p.Revision, AccountID: p.Primary.AccountID, Model: p.Model}, nil
}

func (r *accountRepository) CompleteAIOpsAutoDispatchProbe(ctx context.Context, job service.AIOpsAutoDispatchProbeJob, passed bool, firstToken *int64) error {
	tx, err := r.aiOpsTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var currentRevision int64
	if err = tx.QueryRowContext(ctx, `SELECT revision FROM ai_ops_auto_dispatch_policies WHERE id=$1 FOR UPDATE`, job.PolicyID).Scan(&currentRevision); err != nil {
		return err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, `SELECT data FROM ai_ops_auto_dispatch_states WHERE policy_id=$1 FOR UPDATE`, job.PolicyID).Scan(&raw); err != nil {
		return err
	}
	var state service.AIOpsAutoDispatchState
	if json.Unmarshal(raw, &state) != nil {
		return service.ErrAIOpsUnavailable
	}
	status := "failed"
	if passed {
		status = "passed"
	}
	result, err := tx.ExecContext(ctx, `UPDATE ai_ops_auto_dispatch_probes SET status=$2,first_token_ms=$3,finished_at=NOW() WHERE id=$1 AND policy_id=$4 AND policy_revision=$5 AND account_id=$6 AND status='reserved'`, job.ID, status, firstToken, job.PolicyID, job.Revision, job.AccountID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return service.ErrAIOpsConflict
	}
	if state.ProbeLeaseID == job.ID && currentRevision == job.Revision {
		state.ProbeLeaseID = ""
		state.ProbeLeaseUntil = nil
		finished := time.Now().UTC()
		state.LastProbeAt = &finished
		state.History = appendDispatchHistory(state.History, service.AIOpsAutoDispatchHistory{At: finished, Kind: "probe", AccountID: job.AccountID, Detail: status})
	}
	return storeAutoDispatchState(ctx, tx, job.PolicyID, state)
}

func loadAutoDispatchState(ctx context.Context, tx *sql.Tx, policyID int64, rawOut *[]byte) (service.AIOpsAutoDispatchState, error) {
	state := service.AIOpsAutoDispatchState{Status: "disabled", History: []service.AIOpsAutoDispatchHistory{}}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM ai_ops_auto_dispatch_states WHERE policy_id=$1 FOR UPDATE`, policyID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if json.Unmarshal(raw, &state) != nil {
		return state, service.ErrAIOpsUnavailable
	}
	if rawOut != nil {
		*rawOut = raw
	}
	if state.History == nil {
		state.History = []service.AIOpsAutoDispatchHistory{}
	}
	return state, nil
}

func storeAutoDispatchState(ctx context.Context, tx *sql.Tx, policyID int64, state service.AIOpsAutoDispatchState) error {
	if state.History == nil {
		state.History = []service.AIOpsAutoDispatchHistory{}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO ai_ops_auto_dispatch_states(policy_id,status,data) VALUES($1,$2,$3) ON CONFLICT(policy_id) DO UPDATE SET status=EXCLUDED.status,data=EXCLUDED.data,updated_at=NOW()`, policyID, state.Status, string(raw))
	return err
}

func appendDispatchHistory(history []service.AIOpsAutoDispatchHistory, event service.AIOpsAutoDispatchHistory) []service.AIOpsAutoDispatchHistory {
	history = append(history, event)
	if len(history) > 50 {
		history = append([]service.AIOpsAutoDispatchHistory(nil), history[len(history)-50:]...)
	}
	return history
}
