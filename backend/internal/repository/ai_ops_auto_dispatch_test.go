//go:build unit

package repository

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestAutoDispatchRequestStatsDeduplicatesUsageAndErrors(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	start := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	mock.ExpectQuery(regexp.QuoteMeta("WITH usage_requests AS (")).WithArgs(int64(11), start, end, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"total", "failures"}).AddRow(int64(20), int64(7)))
	total, failures, err := autoDispatchRequestStats(context.Background(), tx, 11, start, end, []string{"client_cancelled"})
	require.NoError(t, err)
	require.Equal(t, int64(20), total)
	require.Equal(t, int64(7), failures)
	mock.ExpectCommit()
	require.NoError(t, tx.Commit())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAutoDispatchRequestStatsUsesAccountScopeAndIgnoreCategories(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	start := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	mock.ExpectQuery(regexp.QuoteMeta("category=ANY($4::text[])")).
		WithArgs(int64(42), start, end, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"total", "failures"}).AddRow(int64(12), int64(2)))
	total, failures, err := autoDispatchRequestStats(context.Background(), tx, 42, start, end, []string{"authentication", "client_cancelled"})
	require.NoError(t, err)
	require.Equal(t, int64(12), total)
	require.Equal(t, int64(2), failures)
	mock.ExpectCommit()
	require.NoError(t, tx.Commit())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAutoDispatchAccountsInUseIgnoresInactiveFailoverTimestamp(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	mock.ExpectQuery(regexp.QuoteMeta("s.data->>'failover_at' IS NOT NULL")).
		WithArgs(int64(19)).
		WillReturnRows(sqlmock.NewRows([]string{"config"}))
	inUse, err := autoDispatchAccountsInUse(context.Background(), tx, service.AIOpsAutoDispatchPolicy{
		ID: 19, GroupID: 7, Model: "gpt-test", Mode: "automatic",
		Primary: service.AIOpsAutoDispatchAccount{AccountID: 11},
		Backups: []service.AIOpsAutoDispatchAccount{{AccountID: 12}},
	})
	require.NoError(t, err)
	require.False(t, inUse)
	mock.ExpectCommit()
	require.NoError(t, tx.Commit())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSetAutoDispatchSchedulableBlocksQualityQuarantinedAccount(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(extra->'provider_hold' <> 'null'::jsonb,false) FROM accounts WHERE id=$1 AND ai_ops_revision=$2 AND status='active' AND deleted_at IS NULL FOR UPDATE")).
		WithArgs(int64(12), int64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"provider_held"}).AddRow(false))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT EXISTS(SELECT 1 FROM account_quality_states s JOIN scheduled_test_plans p ON p.id=s.plan_id WHERE p.account_id=$1 AND s.state->>'action'='disable_scheduling')")).
		WithArgs(int64(12)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	_, err = setAutoDispatchSchedulable(context.Background(), tx, 12, 7, true)
	require.ErrorIs(t, err, service.ErrAIOpsQualityBlocked)
	mock.ExpectRollback()
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAutoDispatchKeepsCurrentAccountWhenReplacementProviderHeld(t *testing.T) {
	for _, restore := range []bool{false, true} {
		name, target := "rotate", int64(13)
		if restore {
			name, target = "restore", 11
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			ctx := context.Background()
			mock.ExpectBegin()
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(extra->'provider_hold' <> 'null'::jsonb,false) FROM accounts WHERE id=$1 AND ai_ops_revision=$2 AND status='active' AND deleted_at IS NULL FOR UPDATE")).
				WithArgs(target, int64(7)).
				WillReturnRows(sqlmock.NewRows([]string{"provider_held"}).AddRow(true))
			now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			p := service.AIOpsAutoDispatchPolicy{
				Primary: service.AIOpsAutoDispatchAccount{AccountID: 11, Revision: 7},
				Backups: []service.AIOpsAutoDispatchAccount{{AccountID: 12}, {AccountID: 13, Revision: 7}},
			}
			state := service.AIOpsAutoDispatchState{Status: "failover_active", ActiveBackupID: 12, PrimaryRevision: 7, BackupRevisions: map[int64]int64{12: 8}, FailoverAt: &now}
			var changed []int64
			if restore {
				changed, err = restoreAutoDispatch(ctx, tx, p, &state, now, "primary_recovered")
				require.NoError(t, err)
				require.Equal(t, "manual_intervention", state.Status)
			} else {
				changed, err = rotateAutoDispatchBackup(ctx, tx, p, &state, now)
				require.ErrorIs(t, err, service.ErrAIOpsConflict)
			}
			require.Empty(t, changed)
			require.Equal(t, int64(12), state.ActiveBackupID)
			require.NotNil(t, state.FailoverAt)
			mock.ExpectRollback()
			require.NoError(t, tx.Rollback())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestAutoDispatchDisableTransfersSchedulingOwnershipFromQuality(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	mock.ExpectQuery(regexp.QuoteMeta("UPDATE accounts SET schedulable=$3,updated_at=NOW() WHERE id=$1 AND ai_ops_revision=$2 AND status='active' AND deleted_at IS NULL RETURNING ai_ops_revision")).
		WithArgs(int64(12), int64(7), false).
		WillReturnRows(sqlmock.NewRows([]string{"ai_ops_revision"}).AddRow(int64(7)))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE account_quality_states s")).
		WithArgs(int64(12)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	_, err = setAutoDispatchSchedulable(context.Background(), tx, 12, 7, false)
	require.NoError(t, err)
	mock.ExpectRollback()
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRestoreAutoDispatchKeepsBackupWhenPrimaryIsQualityBlocked(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(extra->'provider_hold' <> 'null'::jsonb,false) FROM accounts WHERE id=$1 AND ai_ops_revision=$2 AND status='active' AND deleted_at IS NULL FOR UPDATE")).
		WithArgs(int64(11), int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"provider_held"}).AddRow(false))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT EXISTS(SELECT 1 FROM account_quality_states s JOIN scheduled_test_plans p ON p.id=s.plan_id WHERE p.account_id=$1 AND s.state->>'action'='disable_scheduling')")).
		WithArgs(int64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	failoverAt := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	state := service.AIOpsAutoDispatchState{Status: "failover_active", ActiveBackupID: 12, PrimaryRevision: 4, BackupRevisions: map[int64]int64{12: 8}, FailoverAt: &failoverAt}
	changed, err := restoreAutoDispatch(context.Background(), tx, service.AIOpsAutoDispatchPolicy{Primary: service.AIOpsAutoDispatchAccount{AccountID: 11, Revision: 4}}, &state, failoverAt.Add(time.Hour), "primary_recovered")
	require.NoError(t, err)
	require.Empty(t, changed)
	require.Equal(t, "quality_blocked_primary", state.Status)
	require.Equal(t, int64(12), state.ActiveBackupID)
	require.NotNil(t, state.FailoverAt)
	mock.ExpectRollback()
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAutoDispatchQualityBlockedAccountsReturnsOnlyActiveQuarantines(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DISTINCT p.account_id")).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"account_id"}).AddRow(int64(12)))
	blocked, err := autoDispatchQualityBlockedAccounts(context.Background(), tx, []int64{11, 12, 13})
	require.NoError(t, err)
	require.Equal(t, map[int64]bool{12: true}, blocked)
	mock.ExpectRollback()
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAutoDispatchPoolWriteErrorMapsDuplicateNameConflict(t *testing.T) {
	for _, constraint := range []string{"ai_ops_auto_dispatch_policies_scope_pool_name_uidx", "ai_ops_auto_dispatch_policies_global_pool_name_uidx"} {
		err := autoDispatchPoolWriteError(&pq.Error{Code: "23505", Constraint: constraint})
		require.ErrorIs(t, err, service.ErrAIOpsConflict)
	}
	other := &pq.Error{Code: "23505", Constraint: "some_other_unique_index"}
	require.Same(t, other, autoDispatchPoolWriteError(other))
}
