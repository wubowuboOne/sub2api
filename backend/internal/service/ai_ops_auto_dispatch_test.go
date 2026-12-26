//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAIOpsAutoDispatchPolicyValidation(t *testing.T) {
	base := AIOpsAutoDispatchPolicy{
		Name: "Primary pool", GroupID: 7, Model: "gpt-test", Mode: "automatic",
		Primary:          AIOpsAutoDispatchAccount{AccountID: 11, Revision: 2},
		Backups:          []AIOpsAutoDispatchAccount{{AccountID: 12, Revision: 3}, {AccountID: 13, Revision: 4}},
		ErrorRatePercent: 30, WindowMinutes: 5, MinSamples: 10,
		RecoverySuccessPercent: 90, RecoveryFirstTokenP95MS: 15000,
		RecoveryProbeCount: 5, ProbeIntervalSeconds: 60,
		IgnoredErrorCategories: []string{"client_cancelled", "context_limit"},
	}
	if !base.Valid() {
		t.Fatal("valid multi-backup policy was rejected")
	}
	modelIndependent := base
	modelIndependent.Model = ""
	if !modelIndependent.Valid() {
		t.Fatal("model-independent automatic policy was rejected")
	}
	globalPool := base
	globalPool.GroupID = 0
	if !globalPool.Valid() {
		t.Fatal("global automatic policy was rejected")
	}
	tests := []struct {
		name   string
		change func(*AIOpsAutoDispatchPolicy)
	}{
		{"unsupported mode", func(p *AIOpsAutoDispatchPolicy) { p.Mode = "observe" }},
		{"duplicate account", func(p *AIOpsAutoDispatchPolicy) { p.Backups[1].AccountID = p.Primary.AccountID }},
		{"missing automatic primary", func(p *AIOpsAutoDispatchPolicy) { p.Primary.AccountID = 0 }},
		{"empty automatic backups", func(p *AIOpsAutoDispatchPolicy) { p.Backups = nil }},
		{"invalid rate", func(p *AIOpsAutoDispatchPolicy) { p.ErrorRatePercent = 101 }},
		{"invalid first token threshold", func(p *AIOpsAutoDispatchPolicy) { p.RecoveryFirstTokenP95MS = 99 }},
		{"invalid probe interval", func(p *AIOpsAutoDispatchPolicy) { p.ProbeIntervalSeconds = 14 }},
		{"blank pool name", func(p *AIOpsAutoDispatchPolicy) { p.Name = " " }},
		{"unknown ignored category", func(p *AIOpsAutoDispatchPolicy) { p.IgnoredErrorCategories = []string{"made_up"} }},
		{"duplicate ignored category", func(p *AIOpsAutoDispatchPolicy) {
			p.IgnoredErrorCategories = []string{"context_limit", "context_limit"}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy := base
			policy.Backups = append([]AIOpsAutoDispatchAccount(nil), base.Backups...)
			test.change(&policy)
			if policy.Valid() {
				t.Fatal("invalid policy was accepted")
			}
		})
	}
	disabled := AIOpsAutoDispatchPolicy{Name: "Pool A", GroupID: 7, Model: "gpt-test", Mode: "disabled", ErrorRatePercent: 30, WindowMinutes: 5, MinSamples: 10, RecoverySuccessPercent: 90, RecoveryFirstTokenP95MS: 15000, RecoveryProbeCount: 5, ProbeIntervalSeconds: 60}
	if !disabled.Valid() {
		t.Fatal("default-off policy without selected accounts was rejected")
	}
}

func TestAIOpsAutoDispatchErrorIgnoreTemplatesMatchMonitorDefaults(t *testing.T) {
	templates := AIOpsAutoDispatchErrorIgnoreTemplates()
	if len(templates) != 2 || templates[0].ID != "none" || len(templates[0].Categories) != 0 {
		t.Fatalf("unexpected ignore templates: %#v", templates)
	}
	if templates[1].ID != "channel_monitor_v2_default" || len(templates[1].Categories) != len(DefaultChannelMonitorV2IgnoredErrorCategories) {
		t.Fatalf("default template does not match channel monitor: %#v", templates[1])
	}
	for i, category := range DefaultChannelMonitorV2IgnoredErrorCategories {
		if templates[1].Categories[i] != category {
			t.Fatalf("category %d = %q, want %q", i, templates[1].Categories[i], category)
		}
	}
}

type autoDispatchTickTestResult struct {
	job        AIOpsAutoDispatchProbeJob
	passed     bool
	firstToken *int64
}

type autoDispatchTickTestRepo struct {
	AccountRepository
	jobs      []AIOpsAutoDispatchProbeJob
	tickErr   error
	completed chan autoDispatchTickTestResult
}

func (r *autoDispatchTickTestRepo) ListAIOpsAutoDispatch(context.Context) ([]AIOpsAutoDispatchSnapshot, error) {
	return nil, nil
}

func (r *autoDispatchTickTestRepo) SaveAIOpsAutoDispatch(_ context.Context, p AIOpsAutoDispatchPolicy, _ int64) (AIOpsAutoDispatchPolicy, error) {
	return p, nil
}

func (r *autoDispatchTickTestRepo) AIOpsAutoDispatchTick(context.Context, bool, bool) ([]AIOpsAutoDispatchProbeJob, error) {
	return r.jobs, r.tickErr
}

func (r *autoDispatchTickTestRepo) CompleteAIOpsAutoDispatchProbe(_ context.Context, job AIOpsAutoDispatchProbeJob, passed bool, firstToken *int64) error {
	r.completed <- autoDispatchTickTestResult{job: job, passed: passed, firstToken: firstToken}
	return nil
}

func TestRunAIOpsAutoDispatchTickExecutesJobsReturnedAlongsidePolicyError(t *testing.T) {
	t.Setenv("SUB2API_AI_OPS_CONTROL_ENABLED", "true")
	job := AIOpsAutoDispatchProbeJob{ID: "probe-1", PolicyID: 3, Revision: 4, AccountID: 5, Model: "gpt-test"}
	repo := &autoDispatchTickTestRepo{
		jobs:      []AIOpsAutoDispatchProbeJob{job},
		tickErr:   errors.New("another policy failed"),
		completed: make(chan autoDispatchTickTestResult, 1),
	}
	firstToken := int64(321)
	s := &OpsService{
		accountRepo:  repo,
		aiOpsContext: context.Background(),
		aiOpsAutoDispatchProbeRunner: func(context.Context, int64, string) (bool, *int64, error) {
			return true, &firstToken, nil
		},
	}
	s.runAIOpsAutoDispatchTick(context.Background())
	select {
	case result := <-repo.completed:
		s.aiOpsProbeWG.Wait()
		if result.job != job || !result.passed || result.firstToken == nil || *result.firstToken != firstToken {
			t.Fatalf("unexpected probe completion: %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("valid recovery probe was dropped because another policy failed")
	}
}

func TestRunAIOpsAutoDispatchTickSkipsJobsAfterCancellation(t *testing.T) {
	t.Setenv("SUB2API_AI_OPS_CONTROL_ENABLED", "true")
	repo := &autoDispatchTickTestRepo{
		jobs:      []AIOpsAutoDispatchProbeJob{{ID: "probe-canceled", PolicyID: 3, Revision: 4, AccountID: 5, Model: "gpt-test"}},
		completed: make(chan autoDispatchTickTestResult, 1),
	}
	runnerCalled := false
	s := &OpsService{
		accountRepo:  repo,
		aiOpsContext: context.Background(),
		aiOpsAutoDispatchProbeRunner: func(context.Context, int64, string) (bool, *int64, error) {
			runnerCalled = true
			return false, nil, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.runAIOpsAutoDispatchTick(ctx)
	if runnerCalled || len(repo.completed) != 0 {
		t.Fatal("canceled tick must not start or complete a paid recovery probe")
	}
}
