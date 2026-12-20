//go:build integration

package repository

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/qualityqueue"
	"github.com/Wei-Shaw/sub2api/internal/pkg/qualityqueue/queuetest"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func errorAccountSkipResult(plan *service.ScheduledTestPlan, start, until time.Time) *service.ScheduledTestResult {
	return &service.ScheduledTestResult{PlanID: plan.ID, Status: "skipped", ErrorMessage: "account_status_error", StartedAt: start, FinishedAt: start,
		PelicanConfig: plan.PelicanConfig, QualityRoundID: until.Format(time.RFC3339Nano)}
}

func TestQualityErrorAccountCronAndHistory(t *testing.T) {
	ctx := context.Background()
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", RetestRestMinutes: 5})
	require.Equal(t, "scheduling_disabled", f.apply("failed"))
	first := time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Minute)
	lastRun := first.Add(-time.Minute)
	require.NoError(t, f.plans.FinishPelican(ctx, f.plan.ID, f.until, lastRun))
	_, err := integrationDB.Exec(`UPDATE account_quality_states SET state=jsonb_set(state,'{retest_after}',to_jsonb($2::timestamptz)) WHERE plan_id=$1`, f.plan.ID, lastRun)
	require.NoError(t, err)
	var ownershipBefore, ownershipAfter string
	require.NoError(t, integrationDB.QueryRow(`SELECT state::text FROM account_quality_states WHERE plan_id=$1`, f.plan.ID).Scan(&ownershipBefore))
	f.exec(`UPDATE accounts SET status='error',error_message='private error details' WHERE id=$1`)
	f.plan.CronExpression, f.plan.NextRunAt = "* * * * *", &first
	cfg := f.plan.PelicanConfig
	cfg.QuestionKind, cfg.Prompt, cfg.ParallelCount, cfg.Quality.ExpectedAnswer = "candy", "Test question", 2, "21"
	cfg.ModelIDs = []string{f.plan.ModelID, "gpt-6-sol"}
	plan, err := f.plans.Update(ctx, f.plan)
	require.NoError(t, err)

	for due := first; due.Before(first.Add(2 * time.Minute)); due = due.Add(time.Minute) {
		next, until := due.Add(time.Minute), due.Add(15*time.Minute)
		claimed, err := f.plans.ClaimPelican(ctx, plan, due, until, next)
		require.NoError(t, err)
		require.True(t, claimed)
		result := errorAccountSkipResult(plan, due, until)
		saved, err := f.plans.FinishErrorAccountSkippedPelican(ctx, plan, until, result)
		require.NoError(t, err)
		require.True(t, saved)
		saved, err = f.plans.FinishErrorAccountSkippedPelican(ctx, plan, until, result)
		require.NoError(t, err)
		require.False(t, saved, "an already released lease cannot record a second skip")
		plan, err = f.plans.GetByID(ctx, plan.ID)
		require.NoError(t, err)
		require.Nil(t, plan.RunningUntil)
		require.WithinDuration(t, next, *plan.NextRunAt, 0)
		require.WithinDuration(t, lastRun, *plan.LastRunAt, 0)
		claimed, err = f.plans.ClaimPelican(ctx, plan, due, until, next)
		require.NoError(t, err)
		require.False(t, claimed, "the same Cron instant cannot run twice")
	}
	require.NoError(t, integrationDB.QueryRow(`SELECT state::text FROM account_quality_states WHERE plan_id=$1`, plan.ID).Scan(&ownershipAfter))
	require.Equal(t, ownershipBefore, ownershipAfter)
	require.Equal(t, 1, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND status='error' AND NOT schedulable`))

	results := NewScheduledTestResultRepository(integrationDB)
	scheduled := service.NewScheduledTestService(f.plans, results)
	history, err := scheduled.ListQualityHistory(ctx, 0)
	require.NoError(t, err)
	var skips int
	for _, item := range history.Items {
		if item.PlanID != plan.ID {
			continue
		}
		skips++
		require.Equal(t, "skipped", item.Status)
		require.Equal(t, "account_status_error", item.ErrorMessage)
		require.Equal(t, []int64{item.ID}, item.ResultIDs)
		require.Empty(t, item.QualityAction)
		require.Nil(t, item.QualityJudgment)
		require.Equal(t, 1, item.SkippedCount)
		require.Zero(t, item.TotalCount)
		require.Zero(t, item.PassedCount)
	}
	require.Equal(t, 2, skips)

	f.exec(`UPDATE accounts SET status='active' WHERE id=$1`)
	models := cfg.ModelIDs
	var probes atomic.Int32
	runner := service.NewQuotaTriggerRunnerForTesting(scheduled, NewAccountRepository(integrationEntClient, integrationDB, nil), nil, models,
		func(_ context.Context, _ int64, _ string, cfg *service.PelicanTestConfig) (*service.ScheduledTestResult, error) {
			probes.Add(1)
			return &service.ScheduledTestResult{Status: "failed", ErrorMessage: "upstream_503", PelicanConfig: cfg}, nil
		})
	due := *plan.NextRunAt
	require.True(t, runner.RunQuotaScheduledPlanForTesting(ctx, plan))
	plan, err = f.plans.GetByID(ctx, plan.ID)
	require.NoError(t, err)
	require.True(t, plan.NextRunAt.After(due))
	require.False(t, runner.RunQuotaScheduledPlanForTesting(ctx, plan), "recovery does not make any older Cron round runnable")
	require.EqualValues(t, 1, probes.Load(), "recovery runs only the original direct retest at the new due time")
}

func TestQualityErrorAccountRetainsPending5xx(t *testing.T) {
	ctx := context.Background()
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", TriggerOnUpstream5xx: true})
	now := time.Now().UTC().Truncate(time.Millisecond)
	lastRun := now.Add(-2 * time.Minute)
	require.NoError(t, f.plans.FinishPelican(ctx, f.plan.ID, f.until, lastRun))
	f.exec(`UPDATE accounts SET status='error',error_message='API returned 401' WHERE id=$1`)
	_, err := integrationDB.Exec(`UPDATE scheduled_test_plans SET next_run_at=$2 WHERE id=$1`, f.plan.ID, now.Add(-time.Minute))
	require.NoError(t, err)
	plan, err := f.plans.GetByID(ctx, f.plan.ID)
	require.NoError(t, err)

	redis := miniredis.RunT(t)
	client := queuetest.NewClient(redis.Addr())
	t.Cleanup(func() { _ = client.Close() })
	queue := qualityqueue.NewRedis(client)
	signalAt := now.Add(-time.Second)
	require.NoError(t, queue.Enqueue(ctx, f.account, signalAt))
	results := NewScheduledTestResultRepository(integrationDB)
	var probes int
	runner := service.NewQuotaTriggerRunnerForTesting(service.NewScheduledTestService(f.plans, results), NewAccountRepository(integrationEntClient, integrationDB, nil), queue, []string{plan.ModelID},
		func(_ context.Context, _ int64, _ string, cfg *service.PelicanTestConfig) (*service.ScheduledTestResult, error) {
			probes++
			return &service.ScheduledTestResult{Status: "failed", ErrorMessage: "upstream_503", PelicanConfig: cfg}, nil
		})
	require.False(t, runner.RunQuotaScheduledPlanForTesting(ctx, plan))
	require.Zero(t, probes)
	skipped, err := f.plans.GetByID(ctx, plan.ID)
	require.NoError(t, err)
	require.Nil(t, skipped.RunningUntil)
	require.WithinDuration(t, lastRun, *skipped.LastRunAt, 0)
	pending, err := queue.Pending(ctx, now.Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NoError(t, runner.RunQualityTriggerForTesting(ctx, pending[0]))
	require.Equal(t, 1, probes, "the skipped Cron round must not acknowledge the pending 5xx probe")
	pending, err = queue.Pending(ctx, now.Add(-time.Hour))
	require.NoError(t, err)
	require.Empty(t, pending)
	stored, err := results.ListByPlanID(ctx, plan.ID, 10)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	require.Equal(t, "upstream_5xx", stored[0].PelicanConfig.TriggerSource)
	require.Equal(t, "account_status_error", stored[1].ErrorMessage)
}

func TestQualityErrorAccountSkipFences(t *testing.T) {
	for _, change := range []string{"expired", "saved", "paused", "newer lease"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling"})
			plan, oldLease := f.plan, f.until
			var newerLease *time.Time
			switch change {
			case "expired", "newer lease":
				oldLease = time.Now().Add(-time.Minute).Truncate(time.Microsecond)
				_, err := integrationDB.Exec(`UPDATE scheduled_test_plans SET running_until=$2 WHERE id=$1`, f.plan.ID, oldLease)
				require.NoError(t, err)
				if change == "newer lease" {
					f.claim()
					newerLease = &f.until
				}
			case "saved", "paused":
				edited := *f.plan
				edited.Enabled = change != "paused"
				next := f.until.Add(time.Hour)
				edited.NextRunAt = &next
				_, err := f.plans.Update(ctx, &edited)
				require.NoError(t, err)
			}
			before, err := f.plans.GetByID(ctx, f.plan.ID)
			require.NoError(t, err)
			saved, err := f.plans.FinishErrorAccountSkippedPelican(ctx, plan, oldLease, errorAccountSkipResult(plan, time.Now(), oldLease))
			require.NoError(t, err)
			require.False(t, saved)
			current, err := f.plans.GetByID(ctx, f.plan.ID)
			require.NoError(t, err)
			require.WithinDuration(t, *before.NextRunAt, *current.NextRunAt, 0)
			if newerLease != nil {
				require.NotNil(t, current.RunningUntil)
				require.WithinDuration(t, *newerLease, *current.RunningUntil, 0)
			} else {
				require.Nil(t, current.RunningUntil)
			}
			stored, err := NewScheduledTestResultRepository(integrationDB).ListByPlanID(ctx, f.plan.ID, 10)
			require.NoError(t, err)
			require.Empty(t, stored)
		})
	}
}
