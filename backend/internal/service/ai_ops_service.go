package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
)

// This host switch is independent of model prompts and persisted policy. An
// upgrade never opts a deployment into production account modifications.
func (s *OpsService) AIOpsControlEnabled() bool {
	return s != nil && os.Getenv("SUB2API_AI_OPS_CONTROL_ENABLED") == "true" &&
		(s.cfg == nil || (s.cfg.Runtime.Role != config.RuntimeRoleGateway && s.cfg.Runtime.RegionalSchedulerFile == ""))
}

func (s *OpsService) AIOpsRepository() (AIOpsRepository, error) {
	if s == nil || s.accountRepo == nil {
		return nil, ErrAIOpsUnavailable
	}
	repo, ok := s.accountRepo.(AIOpsRepository)
	if !ok {
		return nil, ErrAIOpsUnavailable
	}
	return repo, nil
}

// The application, not the SDK, owns reconciliation and policy-authorized
// actions. The repository serializes globally across full instances and fences
// each write against current policy, capacity, account and action ownership.
func (s *OpsService) StartAIOpsController(ctx context.Context) {
	if s == nil || (s.cfg != nil && (s.cfg.Runtime.Role == config.RuntimeRoleGateway || s.cfg.Runtime.RegionalSchedulerFile != "")) {
		return
	}
	repo, err := s.AIOpsRepository()
	if err != nil {
		return
	}
	s.aiOpsMu.Lock()
	defer s.aiOpsMu.Unlock()
	if s.aiOpsCancel != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	workerCtx, cancel := context.WithCancel(ctx)
	s.aiOpsCancel = cancel
	s.aiOpsContext = workerCtx
	s.aiOpsStopping = false
	done := make(chan struct{})
	s.aiOpsDone = done
	go func() {
		defer close(done)
		ticker := time.NewTicker(15 * time.Second)
		lastLegacyTick := time.Time{}
		defer ticker.Stop()
		for {
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
			}
			emergencyCtx, emergencyCancel := context.WithTimeout(workerCtx, 12*time.Second)
			if emergency, e := s.AIOpsEmergencyRepository(); e == nil {
				if e = emergency.AIOpsEmergencyTick(emergencyCtx, s.AIOpsControlEnabled(), s.GetAIOpsFoundation); e != nil {
					slog.Warn("AI emergency cycle deferred")
				}
			}
			emergencyCancel()
			dispatchCtx, dispatchCancel := context.WithTimeout(workerCtx, 10*time.Second)
			s.runAIOpsAutoDispatchTick(dispatchCtx)
			dispatchCancel()
			if !s.AIOpsControlEnabled() || time.Since(lastLegacyTick) < time.Minute {
				continue
			}
			lastLegacyTick = time.Now()
			cycleCtx, cycleCancel := context.WithTimeout(workerCtx, 20*time.Second)
			// Reconcile even when halted: halting new writes must not discard
			// unknown outcomes, propagation checks or preauthorized compensation.
			if err := repo.ReconcileAIOps(cycleCtx); err != nil {
				slog.Warn("AI operations reconciliation incomplete")
			} else if err := repo.AIOpsAutoTick(cycleCtx); err != nil {
				slog.Warn("AI operations automatic cycle deferred")
			}
			cycleCancel()
		}
	}()
}

func (s *OpsService) StopAIOpsController() {
	if s == nil {
		return
	}
	s.aiOpsMu.Lock()
	s.aiOpsStopping = true
	cancel, done := s.aiOpsCancel, s.aiOpsDone
	s.aiOpsMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	s.aiOpsProbeWG.Wait()
	s.aiOpsMu.Lock()
	if s.aiOpsDone == done {
		s.aiOpsCancel, s.aiOpsDone = nil, nil
	}
	s.aiOpsMu.Unlock()
}

func (s *OpsService) SetAIOpsProbeRunner(tests *AccountTestService) {
	if s == nil || tests == nil {
		return
	}
	s.aiOpsMu.Lock()
	defer s.aiOpsMu.Unlock()
	s.aiOpsProbeRunner = func(ctx context.Context, id int64, model, effort string) (bool, error) {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		account, err := tests.accountRepo.GetByID(ctx, id)
		if err != nil || account == nil || !account.IsOpenAIOAuth() || account.IsShadow() || account.IsExcelBPSEnabled() || account.IsSIWCEnabled() || account.IsExcelOAuth() || account.HasManagedOpenAIConnections() {
			return false, ErrAIOpsBlocked
		}
		ctx = context.WithValue(ctx, aiOpsRecoveryProbeKey{}, true)
		w := &pelicanRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: stop}
		c, _ := gin.CreateTestContext(w)
		c.Request = (&http.Request{Header: make(http.Header)}).WithContext(ctx)
		err = tests.TestPelicanAccountConnection(c, id, model, "Reply with exactly OK. Do not use tools or add any other text.", effort)
		answer, message := parsePelicanOutput(w.Body.String())
		if w.overflow || message != "" {
			return false, ErrAIOpsBlocked
		}
		return err == nil && strings.TrimSpace(answer) == "OK", err
	}
	s.aiOpsAutoDispatchProbeRunner = func(ctx context.Context, id int64, model string) (bool, *int64, error) {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		account, err := tests.accountRepo.GetByID(ctx, id)
		if err != nil || account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeAPIKey || account.IsShadow() || account.IsExcelBPSEnabled() || account.IsSIWCEnabled() || account.IsExcelOAuth() || account.HasManagedOpenAIConnections() {
			return false, nil, ErrAIOpsBlocked
		}
		ctx = context.WithValue(ctx, aiOpsRecoveryProbeKey{}, true)
		w := &pelicanRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: stop}
		c, _ := gin.CreateTestContext(w)
		c.Request = (&http.Request{Header: make(http.Header)}).WithContext(ctx)
		err = tests.TestAccountConnection(c, id, model, "Reply with exactly OK. Do not use tools or add any other text.", AccountTestModeDefault)
		answer, message := parseTestSSEOutput(w.Body.String())
		var firstToken *int64
		complete := false
		for _, line := range strings.Split(w.Body.String(), "\n") {
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			var event TestEvent
			if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event) != nil {
				continue
			}
			if event.Type == "test_complete" {
				complete = event.Success
			}
			if event.Type == "timing" && event.Timing != nil && event.Timing.FirstContent.DurationMS != nil {
				ms := int64(*event.Timing.FirstContent.DurationMS)
				firstToken = &ms
			}
		}
		if w.overflow || message != "" {
			return false, firstToken, ErrAIOpsBlocked
		}
		return err == nil && complete && strings.TrimSpace(answer) == "OK", firstToken, err
	}
}

func (s *OpsService) runAIOpsAutoDispatchTick(ctx context.Context) {
	repo, err := s.AIOpsAutoDispatchRepository()
	if err != nil {
		return
	}
	s.aiOpsMu.Lock()
	runner := s.aiOpsAutoDispatchProbeRunner
	parent := s.aiOpsContext
	stopping := s.aiOpsStopping
	s.aiOpsMu.Unlock()
	if stopping || parent == nil {
		return
	}
	jobs, err := repo.AIOpsAutoDispatchTick(ctx, s.AIOpsControlEnabled(), runner != nil)
	if err != nil {
		slog.Warn("AI auto-dispatch cycle incomplete")
	}
	if runner == nil || ctx.Err() != nil || parent.Err() != nil {
		return
	}
	for _, job := range jobs {
		job := job
		s.aiOpsProbeWG.Add(1)
		go func() {
			defer s.aiOpsProbeWG.Done()
			probeCtx, cancel := context.WithTimeout(parent, time.Minute)
			defer cancel()
			passed, firstToken, probeErr := runner(probeCtx, job.AccountID, job.Model)
			if probeErr != nil || probeCtx.Err() != nil {
				passed = false
			}
			finishCtx, finishCancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer finishCancel()
			if err := repo.CompleteAIOpsAutoDispatchProbe(finishCtx, job, passed, firstToken); err != nil {
				slog.Warn("AI auto-dispatch probe outcome unresolved")
			}
		}()
	}
}

type aiOpsRecoveryProbeKey struct{}

// A probe is explicitly authorized and persistently reserved before the paid
// request. A lost response or process crash does not replay that request.
func (s *OpsService) StartAIOpsProbe(ctx context.Context, accountID int64, model string, actorID int64) (AIOpsProbe, error) {
	if !s.AIOpsControlEnabled() {
		return AIOpsProbe{}, ErrAIOpsUnavailable
	}
	repo, err := s.AIOpsRepository()
	if err != nil {
		return AIOpsProbe{}, err
	}
	s.aiOpsMu.Lock()
	defer s.aiOpsMu.Unlock()
	if s.aiOpsStopping || s.aiOpsContext == nil || s.aiOpsProbeRunner == nil {
		return AIOpsProbe{}, ErrAIOpsUnavailable
	}
	probe, err := repo.ReserveAIOpsProbe(ctx, accountID, model, actorID)
	if err != nil {
		return probe, err
	}
	run, parent := s.aiOpsProbeRunner, s.aiOpsContext
	s.aiOpsProbeWG.Add(1)
	go func() {
		defer s.aiOpsProbeWG.Done()
		probeCtx, cancel := context.WithTimeout(parent, time.Minute)
		defer cancel()
		passed, err := run(probeCtx, accountID, probe.Model, probe.Effort)
		if err != nil || probeCtx.Err() != nil {
			passed = false
		}
		finishCtx, finishCancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer finishCancel()
		if _, err := repo.CompleteAIOpsProbe(finishCtx, probe.ID, passed, actorID); err != nil {
			slog.Warn("AI operations recovery probe outcome unresolved")
		}
	}()
	return probe, nil
}
