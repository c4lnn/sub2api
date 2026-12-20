package service

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type errorAccountPlans struct {
	qualityPlanRepo
	afterClaim func(*ScheduledTestPlan)
	skipped    *ScheduledTestResult
}

func (r *errorAccountPlans) ClaimPelican(ctx context.Context, plan *ScheduledTestPlan, now, until, next time.Time) (bool, error) {
	claimed, err := r.qualityPlanRepo.ClaimPelican(ctx, plan, now, until, next)
	if claimed {
		r.afterClaim(plan)
	}
	return claimed, err
}

func (r *errorAccountPlans) FinishErrorAccountSkippedPelican(_ context.Context, _ *ScheduledTestPlan, _ time.Time, result *ScheduledTestResult) (bool, error) {
	r.skipped = result
	return true, nil
}

func (r *errorAccountPlans) FinishTriggeredQuality(ctx context.Context, plan *ScheduledTestPlan, until, finished, _ time.Time) error {
	return r.FinishPelican(ctx, plan.ID, until, finished)
}

type errorAccountLookup struct {
	qualitySupportAccounts
	err error
}

func (r *errorAccountLookup) GetByID(ctx context.Context, id int64) (*Account, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.qualitySupportAccounts.GetByID(ctx, id)
}

func TestQualityErrorAccountScheduledGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       string
		accountErr string
		cleanup    int
		manual     bool
		triggered  bool
		admission  bool
		request401 bool
		lookupErr  bool
		wantSkip   bool
	}{
		{name: "legacy cleanup disabled, OAuth 401", kind: QualityRandomQuestionKind, accountErr: "API returned 401", wantSkip: true},
		{name: "non-authentication error", kind: "candy", accountErr: "invalid account settings", wantSkip: true},
		{name: "state probe with an error account", kind: OpenAICodexStateProbeQuestionKind, accountErr: "API returned 401", wantSkip: true},
		{name: "active but unschedulable", kind: OpenAICodexStateProbeQuestionKind},
		{name: "manual run marker returned by claim", kind: "candy", accountErr: "API returned 401", manual: true},
		{name: "5xx trigger", kind: "candy", accountErr: "API returned 401", triggered: true},
		{name: "2FA admission", kind: "candy", accountErr: "API returned 401", admission: true},
		{name: "401 cleanup enabled", kind: "candy", accountErr: "API returned 401", cleanup: 6},
		{name: "401 during detection", kind: "candy", request401: true},
		{name: "account read fails", kind: "candy", accountErr: "API returned 401", lookupErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := pelicanPlan()
			cfg := plan.PelicanConfig
			cfg.QuestionKind, cfg.ParallelCount = tc.kind, 1
			cfg.Quality = &QualityPolicy{ExpectedAnswer: "21", Action: "disable_scheduling", OAuth401MaxRounds: tc.cleanup, TriggerOnUpstream5xx: tc.triggered}
			if tc.kind == QualityRandomQuestionKind {
				cfg.ModelIDs, cfg.ParallelCount = []string{plan.ModelID, "gpt-6-sol"}, 2
			}
			if tc.kind == "candy" {
				cfg.Quality.Judge = &QualityJudgeConfig{ModelID: "judge", GroupID: 1, Prompt: "Compare answers"}
			}
			if tc.triggered {
				plan.TriggerSource = quality5xxSource
			}
			if tc.admission {
				policy := DefaultOpenAITwoFAAdmissionConfig()
				policy.Enabled, policy.IsolationGroupID = true, 1
				plan.ModelID, cfg.ReasoningEffort, cfg.Prompt = policy.ModelID, policy.ReasoningEffort, CandyPrompt
				cfg.Quality.Action, cfg.Quality.Admission = QualityActionOpenAITwoFAAdmission, &policy
			}
			account := &Account{ID: plan.AccountID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: false}
			if tc.accountErr == "invalid account settings" {
				account.Type = AccountTypeAPIKey
			}
			accounts := &errorAccountLookup{qualitySupportAccounts: qualitySupportAccounts{account: account}}
			plans := &errorAccountPlans{afterClaim: func(p *ScheduledTestPlan) {
				p.ManualQualityRun = tc.manual
				if tc.accountErr != "" {
					account.Status, account.ErrorMessage = StatusError, tc.accountErr
				}
				if tc.lookupErr {
					accounts.err = errors.New("account lookup failed")
				}
			}}
			results := &pelicanResults{}
			accountTest := &AccountTestService{accountRepo: accounts}
			svc := NewScheduledTestService(plans, results)
			svc.accountTests = accountTest
			var catalog, requests, judges atomic.Int32
			svc.qualityModels = func(context.Context, int64) ([]string, error) {
				catalog.Add(1)
				return []string{plan.ModelID, "gpt-6-sol"}, nil
			}
			runner := &ScheduledTestRunnerService{planRepo: plans, scheduledSvc: svc, accountTestSvc: accountTest}
			runner.runPelican = func(_ context.Context, _ int64, _ string, cfg *PelicanTestConfig) (*ScheduledTestResult, error) {
				requests.Add(1)
				if tc.request401 {
					cfg.QualityHTTPStatus = http.StatusUnauthorized
					return &ScheduledTestResult{Status: "failed", ErrorMessage: "upstream 401", DirectOAuth401: true, PelicanConfig: cfg}, nil
				}
				return &ScheduledTestResult{Status: "success", ResponseText: "21", PelicanConfig: cfg, QualityJudgment: &QualityJudgment{Verdict: "correct"}}, nil
			}
			runner.judgeQuality = func(context.Context, int64, *PelicanTestConfig, string) *QualityJudgment {
				judges.Add(1)
				return &QualityJudgment{Verdict: "correct"}
			}

			require.Equal(t, !tc.wantSkip, runner.runOnePlan(context.Background(), plan))
			if tc.wantSkip {
				require.NotNil(t, plans.skipped)
				require.Equal(t, "skipped", plans.skipped.Status)
				require.Equal(t, "account_status_error", plans.skipped.ErrorMessage)
				require.Empty(t, plans.skipped.QualityAction)
				require.Nil(t, plans.skipped.QualityJudgment)
				require.Zero(t, catalog.Load())
				require.Zero(t, requests.Load())
				require.Zero(t, judges.Load())
				require.Empty(t, results.results)
				require.Empty(t, plans.outcomes)
				return
			}
			require.Nil(t, plans.skipped)
			require.Len(t, results.results, 1)
			if tc.lookupErr {
				require.Zero(t, requests.Load())
				require.Equal(t, "model_catalog_unavailable", results.results[0].ErrorMessage)
				return
			}
			require.EqualValues(t, 1, requests.Load())
			if tc.request401 {
				require.Equal(t, "failed", results.results[0].Status)
				require.Equal(t, http.StatusUnauthorized, results.results[0].PelicanConfig.QualityHTTPStatus)
				require.True(t, results.results[0].DirectOAuth401)
			}
		})
	}
}
