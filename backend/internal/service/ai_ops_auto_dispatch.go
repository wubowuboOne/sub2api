package service

import (
	"context"
	"strings"
	"time"
)

type AIOpsAutoDispatchAccount struct {
	AccountID int64 `json:"account_id"`
	Revision  int64 `json:"revision"`
}

type AIOpsAutoDispatchPolicy struct {
	ID                      int64                      `json:"id"`
	Revision                int64                      `json:"revision"`
	Name                    string                     `json:"name"`
	GroupID                 int64                      `json:"group_id"`
	Model                   string                     `json:"model"` // Empty for account-based pools; recovery probes use the account test default.
	Mode                    string                     `json:"mode"`
	Primary                 AIOpsAutoDispatchAccount   `json:"primary"`
	Backups                 []AIOpsAutoDispatchAccount `json:"backups"`
	ErrorRatePercent        int                        `json:"error_rate_percent"`
	WindowMinutes           int                        `json:"window_minutes"`
	MinSamples              int                        `json:"min_samples"`
	RecoverySuccessPercent  int                        `json:"recovery_success_percent"`
	RecoveryFirstTokenP95MS int                        `json:"recovery_first_token_p95_ms"`
	RecoveryProbeCount      int                        `json:"recovery_probe_count"`
	ProbeIntervalSeconds    int                        `json:"probe_interval_seconds"`
	IgnoredErrorCategories  []string                   `json:"ignored_error_categories"`
}

func (p AIOpsAutoDispatchPolicy) Valid() bool {
	if p.GroupID < 0 || (p.Model != "" && !aiOpsModelName.MatchString(p.Model)) || p.ID < 0 || p.Revision < 0 || strings.TrimSpace(p.Name) != p.Name || len([]rune(p.Name)) == 0 || len([]rune(p.Name)) > 80 {
		return false
	}
	if p.Mode != "disabled" && p.Mode != "automatic" {
		return false
	}
	if p.ErrorRatePercent < 1 || p.ErrorRatePercent > 100 || p.WindowMinutes < 1 || p.WindowMinutes > 60 || p.MinSamples < 1 || p.MinSamples > 5000 ||
		p.RecoverySuccessPercent < 1 || p.RecoverySuccessPercent > 100 || p.RecoveryFirstTokenP95MS < 100 || p.RecoveryFirstTokenP95MS > 120000 ||
		p.RecoveryProbeCount < 2 || p.RecoveryProbeCount > 20 || p.ProbeIntervalSeconds < 15 || p.ProbeIntervalSeconds > 3600 {
		return false
	}
	if p.Mode == "automatic" && (p.Primary.AccountID <= 0 || p.Primary.Revision < 0 || len(p.Backups) == 0) {
		return false
	}
	if len(p.Backups) > 20 {
		return false
	}
	allowedCategories := make(map[string]struct{}, len(ChannelMonitorV2ErrorCategories))
	for _, category := range ChannelMonitorV2ErrorCategories {
		allowedCategories[category] = struct{}{}
	}
	if len(p.IgnoredErrorCategories) > len(allowedCategories) {
		return false
	}
	for i, category := range p.IgnoredErrorCategories {
		if _, ok := allowedCategories[category]; !ok {
			return false
		}
		for _, previous := range p.IgnoredErrorCategories[:i] {
			if previous == category {
				return false
			}
		}
	}
	seen := map[int64]bool{}
	if p.Primary.AccountID > 0 {
		seen[p.Primary.AccountID] = true
	}
	for _, account := range p.Backups {
		if account.AccountID <= 0 || account.Revision < 0 || seen[account.AccountID] {
			return false
		}
		seen[account.AccountID] = true
	}
	return true
}

type AIOpsAutoDispatchErrorIgnoreTemplate struct {
	ID         string   `json:"id"`
	Categories []string `json:"categories"`
}

func AIOpsAutoDispatchErrorIgnoreTemplates() []AIOpsAutoDispatchErrorIgnoreTemplate {
	defaultCategories := append([]string(nil), DefaultChannelMonitorV2IgnoredErrorCategories...)
	return []AIOpsAutoDispatchErrorIgnoreTemplate{
		{ID: "none", Categories: []string{}},
		{ID: "channel_monitor_v2_default", Categories: defaultCategories},
	}
}

type AIOpsAutoDispatchHistory struct {
	At        time.Time `json:"at"`
	Kind      string    `json:"kind"`
	AccountID int64     `json:"account_id,omitempty"`
	Requests  int64     `json:"requests,omitempty"`
	Errors    int64     `json:"errors,omitempty"`
	ErrorRate float64   `json:"error_rate,omitempty"`
	Detail    string    `json:"detail"`
}

type AIOpsAutoDispatchProbe struct {
	ID         string     `json:"id"`
	PolicyID   int64      `json:"policy_id"`
	AccountID  int64      `json:"account_id"`
	Status     string     `json:"status"`
	FirstToken *int64     `json:"first_token_ms,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type AIOpsAutoDispatchState struct {
	Status                   string                     `json:"status"`
	QualityBlockedAccountIDs []int64                    `json:"quality_blocked_account_ids,omitempty"`
	ActiveBackupID           int64                      `json:"active_backup_id,omitempty"`
	ActiveBackupIndex        int                        `json:"active_backup_index,omitempty"`
	PrimaryRevision          int64                      `json:"primary_revision,omitempty"`
	BackupRevisions          map[int64]int64            `json:"backup_revisions,omitempty"`
	MeasuredAccountID        int64                      `json:"measured_account_id,omitempty"`
	Requests                 int64                      `json:"requests"`
	Errors                   int64                      `json:"errors"`
	ErrorRate                float64                    `json:"error_rate"`
	ObservedAt               time.Time                  `json:"observed_at,omitempty"`
	FailoverAt               *time.Time                 `json:"failover_at,omitempty"`
	NextProbeAt              *time.Time                 `json:"next_probe_at,omitempty"`
	ProbeLeaseID             string                     `json:"probe_lease_id,omitempty"`
	ProbeLeaseUntil          *time.Time                 `json:"probe_lease_until,omitempty"`
	RecentProbeCount         int                        `json:"recent_probe_count"`
	RecentProbeSuccess       int                        `json:"recent_probe_success"`
	RecentProbeRate          float64                    `json:"recent_probe_success_rate"`
	FirstTokenP95MS          *int64                     `json:"first_token_p95_ms,omitempty"`
	LastProbeAt              *time.Time                 `json:"last_probe_at,omitempty"`
	History                  []AIOpsAutoDispatchHistory `json:"history"`
}

type AIOpsAutoDispatchSnapshot struct {
	Policy AIOpsAutoDispatchPolicy  `json:"policy"`
	State  AIOpsAutoDispatchState   `json:"state"`
	Probes []AIOpsAutoDispatchProbe `json:"probes"`
}

type AIOpsAutoDispatchProbeJob struct {
	ID        string
	PolicyID  int64
	Revision  int64
	AccountID int64
	Model     string
}

type AIOpsAutoDispatchRepository interface {
	ListAIOpsAutoDispatch(context.Context) ([]AIOpsAutoDispatchSnapshot, error)
	SaveAIOpsAutoDispatch(context.Context, AIOpsAutoDispatchPolicy, int64) (AIOpsAutoDispatchPolicy, error)
	AIOpsAutoDispatchTick(context.Context, bool, bool) ([]AIOpsAutoDispatchProbeJob, error)
	CompleteAIOpsAutoDispatchProbe(context.Context, AIOpsAutoDispatchProbeJob, bool, *int64) error
}

func (s *OpsService) AIOpsAutoDispatchRepository() (AIOpsAutoDispatchRepository, error) {
	if s == nil {
		return nil, ErrAIOpsUnavailable
	}
	r, ok := s.accountRepo.(AIOpsAutoDispatchRepository)
	if !ok {
		return nil, ErrAIOpsUnavailable
	}
	return r, nil
}
