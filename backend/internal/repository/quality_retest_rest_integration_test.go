//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/accounttimer"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func qualityRestDeadline(t *testing.T, id int64) *time.Time {
	t.Helper()
	return qualityRestState(t, id).RetestAfter
}

func qualityRestState(t *testing.T, id int64) qualityState {
	t.Helper()
	var raw []byte
	require.NoError(t, integrationDB.QueryRow(`SELECT state FROM account_quality_states WHERE plan_id=$1`, id).Scan(&raw))
	var state qualityState
	require.NoError(t, json.Unmarshal(raw, &state))
	return state
}

func (f *qualityBPSFixture) currentQualityPlan() *service.ScheduledTestPlan {
	f.t.Helper()
	plan, err := f.plans.GetByID(context.Background(), f.plan.ID)
	require.NoError(f.t, err)
	return plan
}

func (f *qualityBPSFixture) expireRest() {
	f.t.Helper()
	f.exec(`UPDATE account_quality_states SET state=jsonb_set(state,'{retest_after}',to_jsonb(NOW()-interval '1 minute')) WHERE plan_id=(SELECT id FROM scheduled_test_plans WHERE account_id=$1)`)
}

func TestQualityOverloadFirstProbeAndRepeatedUnknowns(t *testing.T) {
	ctx := context.Background()
	minutes := 17
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", AutoRestore: true, TriggerOnUpstream5xx: true,
		OverloadRetestMinutes: &minutes, ConfirmRounds: 2})
	current := f.currentQualityPlan
	const enabled = `SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`
	const owned = `SELECT count(*) FROM account_quality_states s JOIN scheduled_test_plans p ON p.id=s.plan_id WHERE p.account_id=$1`
	originalNext := current().NextRunAt
	require.Equal(t, "inconclusive", f.apply("inconclusive"))
	require.Equal(t, 1, f.count(enabled))
	require.Zero(t, f.count(owned))
	require.Equal(t, originalNext, current().NextRunAt)

	// The stored rule is a candy test. Only this execution selected a ticket probe.
	f.exec(`UPDATE scheduled_test_plans SET pelican_config=pelican_config || '{"question_kind":"candy","prompt":"21"}' WHERE account_id=$1`)
	f.plan.TriggerSource = "upstream_5xx"
	require.Equal(t, "scheduling_disabled", f.apply("overload"))
	require.Zero(t, f.count(enabled))
	first := qualityRestState(t, f.plan.ID)
	require.Equal(t, "disable_scheduling", first.Action)
	require.Equal(t, "gpt-6-astra", first.StateProbeModel)
	require.Equal(t, "overload", first.RetestReason)
	require.NotNil(t, first.RetestAfter)
	deadline := *first.RetestAfter
	require.WithinDuration(t, time.Now().Add(17*time.Minute), deadline, 5*time.Second)
	require.True(t, deadline.Before(*originalNext))
	require.NoError(t, f.plans.FinishTriggeredQuality(ctx, f.plan, f.until, time.Now(), time.Now().Add(time.Hour)))
	require.True(t, current().NextRunAt.Equal(deadline))
	require.ErrorContains(t, f.plans.TriggerQuality(ctx, f.plan.ID), "rest period")
	edit := current()
	later := deadline.Add(time.Hour)
	edit.NextRunAt = &later
	newMinutes := 23
	edit.PelicanConfig.Quality.OverloadRetestMinutes = &newMinutes
	updated, err := f.plans.Update(ctx, edit)
	require.NoError(t, err)
	require.True(t, updated.NextRunAt.Equal(deadline))
	require.True(t, current().NextRunAt.Equal(deadline))
	// Force a due cron to exercise the state guard independently of next_run_at.
	f.exec(`UPDATE scheduled_test_plans SET next_run_at=NOW()-interval '1 minute' WHERE account_id=$1`)
	for _, source := range []string{"", "upstream_5xx"} {
		plan := current()
		plan.TriggerSource = source
		restarted := NewScheduledTestPlanRepository(integrationDB)
		ok, err := restarted.ClaimPelican(ctx, plan, deadline.Add(-time.Microsecond), deadline.Add(time.Minute), later)
		require.NoError(t, err)
		require.False(t, ok)
	}

	// Two nodes race for the first probe at the exact deadline.
	type claim struct {
		plan *service.ScheduledTestPlan
		ok   bool
		err  error
	}
	claims := make(chan claim, 2)
	start := make(chan struct{})
	next := deadline.Truncate(5 * time.Minute).Add(5 * time.Minute)
	f.until = deadline.Add(15 * time.Minute)
	for range 2 {
		plan := current()
		go func() {
			<-start
			ok, err := NewScheduledTestPlanRepository(integrationDB).ClaimPelican(ctx, plan, deadline, f.until, next)
			claims <- claim{plan, ok, err}
		}()
	}
	close(start)
	winners := 0
	for range 2 {
		c := <-claims
		require.NoError(t, c.err)
		if c.ok {
			winners++
			f.plan = c.plan
		}
	}
	require.Equal(t, 1, winners)
	require.Zero(t, f.count(enabled), "the deadline authorizes only a probe")
	require.Equal(t, "candy", f.plan.PelicanConfig.QuestionKind)
	require.Equal(t, "inconclusive", f.apply("passed"), "ordinary answers cannot release a ticket hold")
	for range 3 {
		require.Equal(t, first.StateProbeModel, f.plan.StateProbeRetestModel)
		f.plan.PelicanConfig.QuestionKind = service.OpenAICodexStateProbeQuestionKind
		require.Equal(t, "inconclusive", f.apply("inconclusive"))
		require.NoError(t, f.plans.FinishPelican(ctx, f.plan.ID, f.until, next.Add(-time.Second)))
		require.Equal(t, first, qualityRestState(t, f.plan.ID))
		require.Zero(t, f.count(enabled))
		f.plan = current()
		require.True(t, f.plan.NextRunAt.Equal(next))
		now := next
		next, f.until = now.Add(5*time.Minute), now.Add(15*time.Minute)
		ok, err := f.plans.ClaimPelican(ctx, f.plan, now, f.until, next)
		require.NoError(t, err)
		require.True(t, ok)
	}
	f.plan.PelicanConfig.QuestionKind = service.OpenAICodexStateProbeQuestionKind
	require.Equal(t, "already_quarantined", f.apply("failed"))
	require.Nil(t, qualityRestDeadline(t, f.plan.ID), "zero rest keeps the normal schedule")
	require.True(t, current().NextRunAt.Equal(next))
	require.Equal(t, "restored", f.apply("passed"))
	require.Equal(t, 1, f.count(enabled))
	require.Zero(t, f.count(owned))
	require.True(t, current().NextRunAt.Equal(next))
	require.Equal(t, "scheduling_disabled", f.apply("overload"))
	require.WithinDuration(t, time.Now().Add(23*time.Minute), *qualityRestDeadline(t, f.plan.ID), 5*time.Second)
}

func TestQualityOverloadRetestUsesLaterTime(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, source string
		cronDelay    time.Duration
		deadlineWins bool
	}{
		{"scheduled_time_later", "upstream_5xx", time.Hour, false},
		{"rest_deadline_later", "", time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minutes := 17
			f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", TriggerOnUpstream5xx: true, OverloadRetestMinutes: &minutes})
			require.Equal(t, "scheduling_disabled", f.apply("overload"))
			require.NoError(t, f.plans.FinishPelican(ctx, f.plan.ID, f.until, time.Now()))
			f.expireRest()
			expired := qualityRestState(t, f.plan.ID)

			now := time.Now().Add(time.Second).Truncate(time.Microsecond)
			scheduled := now.Add(tc.cronDelay)
			previous := now.Add(-time.Minute)
			if tc.source == "upstream_5xx" {
				previous = scheduled
			}
			f.exec(`UPDATE scheduled_test_plans SET next_run_at=$2 WHERE account_id=$1`, previous)
			f.plan, f.until = f.currentQualityPlan(), now.Add(15*time.Minute)
			f.plan.TriggerSource = tc.source
			claimed, err := f.plans.ClaimPelican(ctx, f.plan, now, f.until, scheduled)
			require.NoError(t, err)
			require.True(t, claimed)

			require.Equal(t, "already_quarantined", f.apply("overload"))
			rested := qualityRestState(t, f.plan.ID)
			require.Equal(t, "overload", rested.RetestReason)
			require.NotNil(t, rested.RetestAfter)
			require.True(t, rested.RetestAfter.After(*expired.RetestAfter))
			require.WithinDuration(t, time.Now().Add(17*time.Minute), *rested.RetestAfter, 5*time.Second)
			want := scheduled
			if tc.deadlineWins {
				require.True(t, rested.RetestAfter.After(scheduled))
				want = *rested.RetestAfter
			} else {
				require.True(t, scheduled.After(*rested.RetestAfter))
			}
			if tc.source == "upstream_5xx" {
				require.NoError(t, f.plans.FinishTriggeredQuality(ctx, f.plan, f.until, now, scheduled.Add(time.Hour)))
			} else {
				require.NoError(t, f.plans.FinishPelican(ctx, f.plan.ID, f.until, now))
			}
			require.True(t, f.currentQualityPlan().NextRunAt.Equal(want))
			require.ErrorContains(t, f.plans.TriggerQuality(ctx, f.plan.ID), "rest period")

			if !tc.deadlineWins {
				svc := service.NewScheduledTestService(f.plans, NewScheduledTestResultRepository(integrationDB))
				edit := f.currentQualityPlan()
				edit.CronExpression = "*/5 * * * *"
				zero := 0
				edit.PelicanConfig.Quality.OverloadRetestMinutes = &zero
				updated, err := svc.UpdatePlan(ctx, edit)
				require.NoError(t, err)
				require.Equal(t, "*/5 * * * *", updated.CronExpression)
				require.True(t, updated.NextRunAt.Equal(want))
				require.True(t, f.currentQualityPlan().NextRunAt.Equal(want))
				require.Equal(t, rested, qualityRestState(t, f.plan.ID))

				f.expireRest()
				f.claim()
				cron := f.currentQualityPlan().NextRunAt
				require.Equal(t, "already_quarantined", f.apply("overload"))
				state := qualityRestState(t, f.plan.ID)
				require.Nil(t, state.RetestAfter)
				require.Empty(t, state.RetestReason)
				require.Equal(t, rested.StateProbeModel, state.StateProbeModel)
				require.Equal(t, cron, f.currentQualityPlan().NextRunAt)
				require.Zero(t, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`))
			}
		})
	}
}

func TestQualityOverloadZeroRestKeepsFirstCron(t *testing.T) {
	zero := 0
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", OverloadRetestMinutes: &zero})
	cron := f.currentQualityPlan().NextRunAt
	require.Equal(t, "scheduling_disabled", f.apply("overload"))
	state := qualityRestState(t, f.plan.ID)
	require.Nil(t, state.RetestAfter)
	require.Empty(t, state.RetestReason)
	require.Equal(t, "disable_scheduling", state.Action)
	require.Equal(t, f.plan.ModelID, state.StateProbeModel)
	require.Equal(t, cron, f.currentQualityPlan().NextRunAt)
	require.Zero(t, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`))
}

func TestQualityOverloadAndDegradedRetestIntervals(t *testing.T) {
	for _, initial := range []string{"failed", "overload"} {
		t.Run(initial, func(t *testing.T) {
			f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", RetestRestMinutes: 2880})
			if initial == "failed" {
				f.plan.PelicanConfig.QuestionKind = "candy"
			}
			require.Equal(t, "scheduling_disabled", f.apply(initial))
			first := qualityRestState(t, f.plan.ID)
			interval := 48 * time.Hour
			if initial == "overload" {
				interval = 10 * time.Minute
			}
			require.WithinDuration(t, time.Now().Add(interval), *first.RetestAfter, 5*time.Second)
			require.NoError(t, f.plans.FinishPelican(context.Background(), f.plan.ID, f.until, time.Now()))
			f.expireRest()
			f.claim()
			require.Equal(t, "already_quarantined", f.apply("overload"))
			overloaded := qualityRestState(t, f.plan.ID)
			require.Equal(t, f.plan.ModelID, overloaded.StateProbeModel)
			require.Equal(t, "overload", overloaded.RetestReason)
			require.NotNil(t, overloaded.RetestAfter)
			require.WithinDuration(t, time.Now().Add(10*time.Minute), *overloaded.RetestAfter, 5*time.Second)
			require.Equal(t, "inconclusive", f.apply("inconclusive"))
			require.Equal(t, overloaded, qualityRestState(t, f.plan.ID))
			require.Equal(t, "already_quarantined", f.apply("failed"))
			renewed := qualityRestState(t, f.plan.ID)
			require.Equal(t, first.AccountVersion, renewed.AccountVersion)
			require.Equal(t, "degraded", renewed.RetestReason)
			require.WithinDuration(t, time.Now().Add(48*time.Hour), *renewed.RetestAfter, 5*time.Second)
			require.Equal(t, "passed", f.apply("passed"))
			require.Zero(t, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`))
		})
	}
}

func TestQualityOverloadStaleRunDoesNotAcquireOwnership(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"paused", `UPDATE scheduled_test_plans SET enabled=false WHERE account_id=$1`},
		{"edited", `UPDATE scheduled_test_plans SET updated_at=updated_at+interval '1 second' WHERE account_id=$1`},
		{"lost lease", `UPDATE scheduled_test_plans SET running_until=NULL WHERE account_id=$1`},
		{"expired lease", `UPDATE scheduled_test_plans SET running_until=NOW()-interval '1 minute' WHERE account_id=$1`},
		{"episode", `INSERT INTO account_quality_states(plan_id,state) SELECT id,'{"quality_5xx_episode":1}' FROM scheduled_test_plans WHERE account_id=$1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", RetestRestMinutes: 60})
			f.exec(tc.mutation)
			before, err := f.plans.GetByID(context.Background(), f.plan.ID)
			require.NoError(t, err)
			if tc.name == "expired lease" {
				f.until = *before.RunningUntil
			}
			for _, outcome := range []string{"overload", "failed"} {
				require.Equal(t, "stale_run", f.apply(outcome))
			}
			after, err := f.plans.GetByID(context.Background(), f.plan.ID)
			require.NoError(t, err)
			require.Equal(t, before.NextRunAt, after.NextRunAt)
			require.Equal(t, 1, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`))
			require.Zero(t, f.count(`SELECT count(*) FROM account_quality_states s JOIN scheduled_test_plans p ON p.id=s.plan_id WHERE p.account_id=$1 AND (s.state ? 'retest_after' OR s.state ? 'action')`))
		})
	}
}

func TestQualityOverloadRestorationGuards(t *testing.T) {
	for _, which := range []string{"already closed", "manual", "bulk", "disabled", "expired", "another owner", "unrelated edit"} {
		t.Run(which, func(t *testing.T) {
			f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", AutoRestore: true})
			ctx := accounttimer.WithManualIntent(context.Background(), 19)
			accounts := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
			if which == "already closed" {
				require.NoError(t, accounts.SetSchedulable(ctx, f.account, false))
				require.Equal(t, "no_change", f.apply("overload"))
				require.Zero(t, f.count(`SELECT count(*) FROM account_quality_states s JOIN scheduled_test_plans p ON p.id=s.plan_id WHERE p.account_id=$1`))
			} else {
				require.Equal(t, "scheduling_disabled", f.apply("overload"))
			}
			want := "passed"
			switch which {
			case "manual":
				require.NoError(t, accounts.SetSchedulable(ctx, f.account, false))
			case "bulk":
				disabled := false
				_, err := accounts.BulkUpdate(ctx, []int64{f.account}, service.AccountBulkUpdate{Schedulable: &disabled})
				require.NoError(t, err)
			case "disabled":
				f.exec(`UPDATE accounts SET status='error' WHERE id=$1`)
				want = "restore_conflict"
			case "expired":
				f.exec(`UPDATE accounts SET expires_at=NOW()-interval '1 minute' WHERE id=$1`)
				want = "restore_conflict"
			case "another owner":
				f.exec(`WITH other AS (INSERT INTO scheduled_test_plans(account_id,model_id,cron_expression,enabled,max_results,pelican_config) VALUES($1,'astra','0 * * * *',false,20,'{"quality":{"action":"enable_bps"}}') RETURNING id)
 INSERT INTO account_quality_states(plan_id,state) SELECT id,'{"action":"disable_scheduling"}' FROM other`)
				want = "action_conflict"
			case "unrelated edit":
				f.exec(`UPDATE accounts SET name='renamed', updated_at=clock_timestamp() WHERE id=$1`)
				want = "restored"
			}
			require.Equal(t, want, f.apply("passed"))
			require.Equal(t, which == "unrelated edit", f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`) == 1)
		})
	}
}

func TestQualityRetestRestStartsOnlyAfterFailureConfirmation(t *testing.T) {
	ctx := context.Background()
	var target, other int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `INSERT INTO groups(name,platform) VALUES('confirmation-target','openai') RETURNING id`).Scan(&target))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `INSERT INTO groups(name,platform) VALUES('confirmation-other','openai') RETURNING id`).Scan(&other))
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM groups WHERE id IN ($1,$2)`, target, other)
	})
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{
		Action: "remove_groups", RemoveGroupIDs: []int64{target}, AutoRestore: true, ConfirmRounds: 2, RetestRestMinutes: 60,
	})
	f.exec(`INSERT INTO account_groups(account_id,group_id) VALUES($1,$2),($1,$3)`, target, other)
	const memberships = `SELECT count(*) FROM account_groups WHERE account_id=$1`

	require.Equal(t, "failure_counted:1/2", f.apply("failed"))
	require.Equal(t, 2, f.count(memberships))
	require.Nil(t, qualityRestDeadline(t, f.plan.ID))

	nextRound := func(outcome string) string {
		t.Helper()
		require.NoError(t, f.plans.FinishPelican(ctx, f.plan.ID, f.until, time.Now()))
		f.claim()
		return f.apply(outcome)
	}
	require.Equal(t, "passed", nextRound("passed"))
	require.Equal(t, "failure_counted:1/2", nextRound("failed"))
	require.Equal(t, "inconclusive", nextRound("inconclusive"))
	require.Equal(t, "groups_removed", nextRound("failed"))
	require.Equal(t, 1, f.count(memberships))
	var remainingGroup int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT group_id FROM account_groups WHERE account_id=$1`, f.account).Scan(&remainingGroup))
	require.Equal(t, other, remainingGroup)
	require.Equal(t, 1, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`))
	require.NotNil(t, qualityRestDeadline(t, f.plan.ID))

	f.expireRest()
	require.Equal(t, "restored", nextRound("passed"))
	require.Equal(t, 2, f.count(memberships))
}

func TestQualityRetestRestBlocksEveryClaimUntilDeadline(t *testing.T) {
	ctx := context.Background()
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", RetestRestMinutes: 60, AutoRestore: true, TriggerOnUpstream5xx: true})
	require.Equal(t, "scheduling_disabled", f.apply("failed"))
	deadline := qualityRestDeadline(t, f.plan.ID)
	require.NotNil(t, deadline)
	require.WithinDuration(t, time.Now().Add(time.Hour), *deadline, 5*time.Second)
	var next time.Time
	require.NoError(t, integrationDB.QueryRow(`SELECT next_run_at FROM scheduled_test_plans WHERE id=$1`, f.plan.ID).Scan(&next))
	require.False(t, next.Before(*deadline))
	require.NoError(t, f.plans.FinishPelican(ctx, f.plan.ID, f.until, time.Now()))
	require.ErrorContains(t, f.plans.TriggerQuality(ctx, f.plan.ID), "rest period")
	// A rule edit/queued trigger can make the cron due again. Neither that nor
	// a new repository instance or a 5xx signal may bypass the durable deadline.
	_, err := integrationDB.Exec(`UPDATE scheduled_test_plans SET next_run_at=NOW()-interval '1 minute' WHERE id=$1`, f.plan.ID)
	require.NoError(t, err)
	for _, source := range []string{"", "upstream_5xx"} {
		restarted := NewScheduledTestPlanRepository(integrationDB)
		plan, err := restarted.GetByID(ctx, f.plan.ID)
		require.NoError(t, err)
		plan.TriggerSource = source
		now := time.Now().Add(time.Second).Truncate(time.Microsecond)
		ok, err := restarted.ClaimPelican(ctx, plan, now, now.Add(15*time.Minute), now.Add(30*time.Minute))
		require.NoError(t, err)
		require.False(t, ok, "all execution sources must respect quality rest")
	}
	_, err = integrationDB.Exec(`UPDATE account_quality_states SET state=jsonb_set(state,'{retest_after}','"2020-01-01T00:00:00Z"') WHERE plan_id=$1`, f.plan.ID)
	require.NoError(t, err)
	require.Equal(t, 0, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`), "expiry cannot restore the account")
	f.claim()
	require.Equal(t, "restored", f.apply("passed"))
	require.Equal(t, 1, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`))
}

func TestQualityRetestRestUnknownDoesNotExtendAndZeroKeepsSchedule(t *testing.T) {
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling", RetestRestMinutes: 60})
	require.Equal(t, "inconclusive", f.apply("inconclusive"))
	require.Zero(t, f.count(`SELECT count(*) FROM account_quality_states WHERE plan_id=(SELECT id FROM scheduled_test_plans WHERE account_id=$1)`))
	require.Equal(t, "scheduling_disabled", f.apply("failed"))
	deadline := qualityRestDeadline(t, f.plan.ID)
	require.Equal(t, "inconclusive", f.apply("inconclusive"))
	require.Equal(t, deadline, qualityRestDeadline(t, f.plan.ID))
	require.Equal(t, "passed", f.apply("passed"))
	require.Equal(t, 0, f.count(`SELECT count(*) FROM accounts WHERE id=$1 AND schedulable`), "auto restore remains opt-in")
	require.Equal(t, "already_quarantined", f.apply("failed"))
	require.True(t, qualityRestDeadline(t, f.plan.ID).After(*deadline), "a new confirmed failure starts a new rest")

	legacy := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: "disable_scheduling"})
	require.Equal(t, "scheduling_disabled", legacy.apply("failed"))
	require.Nil(t, qualityRestDeadline(t, legacy.plan.ID))
	require.NoError(t, legacy.plans.FinishPelican(context.Background(), legacy.plan.ID, legacy.until, time.Now()))
	legacy.claim()
}

func TestQualityRetestRestUsesIndependentModelVerdicts(t *testing.T) {
	f, _, _ := newQualityIsolationFixture(t)
	_, err := integrationDB.Exec(`UPDATE scheduled_test_plans SET pelican_config=jsonb_set(pelican_config,'{quality,retest_rest_minutes}','75') WHERE id=$1`, f.plan.ID)
	require.NoError(t, err)
	f.plan, err = f.plans.GetByID(context.Background(), f.plan.ID)
	require.NoError(t, err)
	f.plan.QualityModelOutcomes = map[string]string{"sol": "failed", "astra": "passed"}
	require.Equal(t, "models_isolated", f.apply("inconclusive"))
	deadline := qualityRestDeadline(t, f.plan.ID)
	require.NotNil(t, deadline)
	require.WithinDuration(t, time.Now().Add(75*time.Minute), *deadline, 5*time.Second)
	account := &service.Account{Platform: service.PlatformOpenAI, Status: "active", Schedulable: true, Extra: f.extra()}
	require.False(t, account.IsSchedulableForModel("sol"))
	require.True(t, account.IsSchedulableForModel("astra"), "resting the test rule must not quarantine a healthy model")
	f.plan.PelicanConfig.Quality.AutoRestore = false
	f.plan.QualityModelOutcomes = map[string]string{"sol": "passed", "astra": "passed"}
	f.apply("failed") // Per-model evidence takes precedence over the aggregate.
	require.Equal(t, deadline, qualityRestDeadline(t, f.plan.ID))
}

func TestQualityRetestRestLegacyModelCooldown(t *testing.T) {
	f := newQualityBPSFixture(t, `{}`, &service.QualityPolicy{Action: service.QualityActionRemoveModel,
		RemoveModels: []string{"gpt-6-astra"}, RetestRestMinutes: 90, AutoRestore: true})
	require.Equal(t, "models_cooled", f.apply("failed"))
	require.NotNil(t, qualityRestDeadline(t, f.plan.ID))
	require.WithinDuration(t, time.Now().Add(90*time.Minute), *qualityRestDeadline(t, f.plan.ID), 5*time.Second)
	require.NoError(t, f.plans.FinishPelican(context.Background(), f.plan.ID, f.until, time.Now()))
	require.ErrorContains(t, f.plans.TriggerQuality(context.Background(), f.plan.ID), "rest period")
}
