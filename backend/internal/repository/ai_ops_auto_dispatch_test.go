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

func TestAutoDispatchPoolWriteErrorMapsDuplicateNameConflict(t *testing.T) {
	for _, constraint := range []string{"ai_ops_auto_dispatch_policies_scope_pool_name_uidx", "ai_ops_auto_dispatch_policies_global_pool_name_uidx"} {
		err := autoDispatchPoolWriteError(&pq.Error{Code: "23505", Constraint: constraint})
		require.ErrorIs(t, err, service.ErrAIOpsConflict)
	}
	other := &pq.Error{Code: "23505", Constraint: "some_other_unique_index"}
	require.Same(t, other, autoDispatchPoolWriteError(other))
}
