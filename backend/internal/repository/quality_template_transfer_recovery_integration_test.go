//go:build integration

package repository

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func (f *qualityTemplateRenameFixture) addTransferGroup(account int64, name string) int64 {
	f.t.Helper()
	var id int64
	require.NoError(f.t, integrationDB.QueryRowContext(f.ctx,
		`INSERT INTO groups(name,platform) VALUES($1,'openai') RETURNING id`, f.name(name)).Scan(&id))
	f.t.Cleanup(func() {
		f.exec(`DELETE FROM account_groups WHERE group_id=$1`, id)
		f.exec(`DELETE FROM groups WHERE id=$1`, id)
	})
	f.exec(`INSERT INTO account_groups(account_id,group_id,priority) VALUES($1,$2,7)`, account, id)
	return id
}

func (f *qualityTemplateRenameFixture) transferGroupPriority(account, group int64) int {
	f.t.Helper()
	var priority int
	require.NoError(f.t, integrationDB.QueryRowContext(f.ctx, `SELECT COALESCE((SELECT priority FROM account_groups WHERE account_id=$1 AND group_id=$2),0)`, account, group).Scan(&priority))
	return priority
}

func (f *qualityTemplateRenameFixture) transferRecoveryPlan(account, oldPlan int64) *service.ScheduledTestPlan {
	f.t.Helper()
	f.exec(`UPDATE scheduled_test_plans SET next_run_at=NOW()-interval '1 second' WHERE id=$1`, oldPlan)
	f.rename(account, f.name("B-001"))
	require.Equal(f.t, 1, f.sync())
	plan := f.onlyPlan(account)
	require.NotEqual(f.t, oldPlan, plan.ID)
	return plan
}

func TestQualityTemplateTransferredScheduleUsesNewRuleEvidence(t *testing.T) {
	for _, autoRestore := range []bool{true, false} {
		name := "auto restore enabled"
		if !autoRestore {
			name = "auto restore disabled"
		}
		t.Run(name, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A-001")
			newTarget := f.addTransferGroup(account, "B-target")
			a, b := f.rule(f.name("A-")), f.rule(f.name("B-"))
			a.ModelID, b.ModelID = "gpt-6-astra", "gpt-6.1-sol"
			b.PelicanConfig.QuestionKind, b.PelicanConfig.Prompt = "candy", service.CandyPrompt
			b.PelicanConfig.Quality = &service.QualityPolicy{Action: "remove_groups", ExpectedAnswer: "21", RemoveGroupIDs: []int64{newTarget}, AutoRestore: autoRestore}
			f.createRule(a, 1)
			f.createRule(b, 0)
			old, until := f.claim(f.onlyPlan(account).ID)
			f.finish(old, until, "failed", "scheduling_disabled")
			next := f.transferRecoveryPlan(account, old.ID)
			before := f.accountSnapshot(account)
			for _, round := range []struct {
				outcome, want string
				incomplete    bool
			}{
				{outcome: "failed", want: "already_quarantined"},
				{outcome: "inconclusive", want: "inconclusive"},
				{outcome: "passed", want: "inconclusive", incomplete: true},
			} {
				claimed, until := f.claim(next.ID)
				claimed.QualityRoundIncomplete = round.incomplete
				f.finish(claimed, until, round.outcome, round.want)
				require.JSONEq(t, before, f.accountSnapshot(account))
			}
			claimed, until := f.claim(next.ID)
			require.Equal(t, b.ModelID, claimed.ModelID)
			require.Empty(t, claimed.StateProbeRetestModel, "A's direct probe cannot replace B's test")
			if !autoRestore {
				f.finish(claimed, until, "passed", "passed")
				require.JSONEq(t, before, f.accountSnapshot(account))
				return
			}
			f.finish(claimed, until, "passed", "restored")
			active, err := f.accounts.GetByID(f.ctx, account)
			require.NoError(t, err)
			require.True(t, active.Schedulable)
			require.Equal(t, 7, f.transferGroupPriority(account, newTarget))
			claimed, until = f.claim(next.ID)
			f.finish(claimed, until, "failed", "groups_removed")
			require.Zero(t, f.transferGroupPriority(account, newTarget))
			active, err = f.accounts.GetByID(f.ctx, account)
			require.NoError(t, err)
			require.True(t, active.Schedulable, "a new failure applies B's action, not A's scheduling hold")
		})
	}
}

func TestQualityTemplateTransferredIsolationRestoresOriginalTargets(t *testing.T) {
	const oldModel, newModel, newPeer = "old-isolated-model", "new-isolated-model", "new-peer-model"
	for _, tc := range []struct{ name, conflict string }{
		{name: "different models and groups"},
		{name: "manual membership replacement", conflict: "membership_already_present"},
		{name: "manual model replacement", conflict: "model_entry_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A-001")
			oldGroup := f.addTransferGroup(account, "A-target")
			newGroup := f.addTransferGroup(account, "B-target")
			isolate := func(search string, group int64, models ...string) *service.QualityRuleTemplate {
				rule := f.rule(search)
				rule.ModelID = models[0]
				rule.PelicanConfig.QuestionKind, rule.PelicanConfig.Prompt = "candy", service.CandyPrompt
				rule.PelicanConfig.ModelIDs = models
				rule.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionIsolateModels, ExpectedAnswer: "21", RemoveGroupIDs: []int64{group}, AutoRestore: true}
				return rule
			}
			f.createRule(isolate(f.name("A-"), oldGroup, oldModel), 1)
			f.createRule(isolate(f.name("B-"), newGroup, newModel, newPeer), 0)
			old, until := f.claim(f.onlyPlan(account).ID)
			old.QualityModelOutcomes = map[string]string{oldModel: "failed"}
			f.finish(old, until, "failed", "groups_removed")
			next := f.transferRecoveryPlan(account, old.ID)
			before := f.accountSnapshot(account)
			probe, until := f.claim(next.ID)
			probe.QualityModelOutcomes = map[string]string{newModel: "passed", newPeer: "skipped"}
			f.finish(probe, until, "passed", "inconclusive")
			require.JSONEq(t, before, f.accountSnapshot(account), "a passing subset cannot release any part of the old hold")

			switch tc.conflict {
			case "membership_already_present":
				f.exec(`INSERT INTO account_groups(account_id,group_id,priority) VALUES($1,$2,17)`, account, oldGroup)
			case "model_entry_changed":
				f.exec(`UPDATE accounts SET extra=jsonb_set(extra,ARRAY['quality_model_isolation',$2,'reason'],'"manual"'::jsonb) WHERE id=$1`, account, oldModel)
			}
			probe, until = f.claim(next.ID)
			probe.QualityModelOutcomes = map[string]string{newModel: "passed", newPeer: "passed"}
			if tc.conflict != "" {
				manual := f.accountSnapshot(account)
				f.finish(probe, until, "passed", "restore_conflict")
				require.NotNil(t, probe.QualityRestoreDiagnostic)
				require.Equal(t, tc.conflict, probe.QualityRestoreDiagnostic.Reason)
				require.JSONEq(t, manual, f.accountSnapshot(account), "the composed restore does not overwrite or partially release a manual change")
				return
			}
			f.finish(probe, until, "passed", "restored")
			require.Equal(t, 7, f.transferGroupPriority(account, oldGroup))
			restored, err := f.accounts.GetByID(f.ctx, account)
			require.NoError(t, err)
			require.NotContains(t, restored.Extra, service.QualityModelIsolationKey)

			probe, until = f.claim(next.ID)
			probe.QualityModelOutcomes = map[string]string{newModel: "failed", newPeer: "failed"}
			f.finish(probe, until, "failed", "groups_removed")
			require.Equal(t, 7, f.transferGroupPriority(account, oldGroup))
			require.Zero(t, f.transferGroupPriority(account, newGroup))
			isolated, err := f.accounts.GetByID(f.ctx, account)
			require.NoError(t, err)
			entries := isolated.Extra[service.QualityModelIsolationKey]
			require.Contains(t, entries, newModel)
			require.Contains(t, entries, newPeer)
			require.NotContains(t, entries, oldModel)
		})
	}
}

func TestQualityTemplateTransferredCooldownChecksConcurrency(t *testing.T) {
	for _, concurrency := range []int{4, 9} {
		name := "owned cap"
		if concurrency != 4 {
			name = "manual concurrency"
		}
		t.Run(name, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A-001")
			f.exec(`UPDATE accounts SET concurrency=12 WHERE id=$1`, account)
			a := f.rule(f.name("A-"))
			a.ModelID = "gpt-6-astra"
			a.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionRemoveModel, RemoveModels: []string{"old-cooldown-model"}, RecoveryConcurrency: 4, AutoRestore: true}
			b := f.rule(f.name("B-"))
			b.ModelID = "gpt-6.1-sol"
			f.createRule(a, 1)
			f.createRule(b, 0)
			old, until := f.claim(f.onlyPlan(account).ID)
			f.finish(old, until, "failed", "models_cooled")
			next := f.transferRecoveryPlan(account, old.ID)
			probe, until := f.claim(next.ID)
			if concurrency != 4 {
				f.exec(`UPDATE accounts SET concurrency=$2 WHERE id=$1`, account, concurrency)
				manual := f.accountSnapshot(account)
				f.finish(probe, until, "passed", "restore_conflict")
				require.NotNil(t, probe.QualityRestoreDiagnostic)
				require.Equal(t, "concurrency_changed", probe.QualityRestoreDiagnostic.Reason)
				require.JSONEq(t, manual, f.accountSnapshot(account), "the old model cooldown is not partially restored")
				return
			}
			f.finish(probe, until, "passed", "restored")
			restored, err := f.accounts.GetByID(f.ctx, account)
			require.NoError(t, err)
			require.Equal(t, 12, restored.Concurrency)
			require.NotContains(t, restored.Extra, "model_rate_limits")
		})
	}
}

func TestQualityTemplateTransferredNativeRampContinues(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	newTarget := f.addTransferGroup(account, "B-target")
	f.exec(`UPDATE accounts SET concurrency=12 WHERE id=$1`, account)
	cfg := service.DefaultOAuthAutoConfig()
	cfg.UpgradeEnabled, cfg.UpgradeGroupIDs = true, []int64{f.group}
	cfg.MaxConcurrency, cfg.UpgradeStep, cfg.SuccessesPerStep, cfg.CooldownSeconds = 12, 8, 1, 1
	cfg.Revision = f.name("ramp")
	var prior string
	priorErr := integrationDB.QueryRowContext(f.ctx, `SELECT value FROM settings WHERE key=$1`, service.SettingKeyOAuthAutoConfig).Scan(&prior)
	if priorErr != nil {
		require.ErrorIs(t, priorErr, sql.ErrNoRows)
	}
	t.Cleanup(func() {
		f.exec(`DELETE FROM account_auto_config_events WHERE account_id=$1`, account)
		if priorErr == nil {
			f.exec(`UPDATE settings SET value=$2 WHERE key=$1`, service.SettingKeyOAuthAutoConfig, prior)
		} else {
			f.exec(`DELETE FROM settings WHERE key=$1`, service.SettingKeyOAuthAutoConfig)
		}
	})
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	f.exec(`INSERT INTO settings(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, service.SettingKeyOAuthAutoConfig, string(raw))

	a, b := f.rule(f.name("A-")), f.rule(f.name("B-"))
	a.ModelID, b.ModelID = "gpt-6-astra", "gpt-6.1-sol"
	a.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionRemoveModel, RemoveModels: []string{a.ModelID}, RecoveryConcurrency: 4, AutoRestore: true, TriggerOnUpstream5xx: true}
	b.PelicanConfig.Quality = &service.QualityPolicy{Action: "remove_groups", RemoveGroupIDs: []int64{newTarget}, AutoRestore: true}
	f.createRule(a, 1)
	f.createRule(b, 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.finish(old, until, "failed", "models_cooled")
	old, until = f.claim(old.ID)
	f.finish(old, until, "passed", "recovery_started")
	next := f.transferRecoveryPlan(account, old.ID)
	before := f.accountSnapshot(account)
	probe, until := f.claim(next.ID)
	f.finish(probe, until, "passed", "recovery_started")
	require.JSONEq(t, before, f.accountSnapshot(account), "takeover must not reset the existing ramp or force its target")

	repo := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	require.NoError(t, repo.RecordConcurrencyResult(f.ctx, service.AccountConcurrencyResult{AccountID: account, StartedAt: time.Now().Add(2 * time.Second), Success: true}, cfg))
	fullyRecovered, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	require.Equal(t, 12, fullyRecovered.Concurrency)
	probe, until = f.claim(next.ID)
	f.finish(probe, until, "failed", "groups_removed")
	require.Zero(t, f.transferGroupPriority(account, newTarget), "once the ramp finishes, B uses its own quarantine action")
}

func TestQualityTemplateTransferred5xxFencesEarlierPass(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a, b := f.rule(f.name("A-")), f.rule(f.name("B-"))
	a.ModelID, b.ModelID = "gpt-6-astra", "gpt-6.1-sol"
	b.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionRemoveModel, RemoveModels: []string{b.ModelID}, RecoveryConcurrency: 2, AutoRestore: true, TriggerOnUpstream5xx: true}
	f.createRule(a, 1)
	f.createRule(b, 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.finish(old, until, "failed", "scheduling_disabled")
	next := f.transferRecoveryPlan(account, old.ID)
	probe, until := f.claim(next.ID)
	before := f.accountSnapshot(account)
	repo := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	require.NoError(t, repo.ApplyQuality5xx(f.ctx, account))
	probe.QualityModelOutcomes = map[string]string{b.ModelID: "passed"}
	f.finish(probe, until, "passed", "stale_run")
	require.JSONEq(t, before, f.accountSnapshot(account), "5xx does not add B's concurrency or model hold during takeover")
	probe, until = f.claim(next.ID)
	probe.QualityModelOutcomes = map[string]string{b.ModelID: "passed"}
	f.finish(probe, until, "passed", "restored")
	restored, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	require.True(t, restored.Schedulable)
}

func TestQualityTemplateTransferredFirstRetestCannotBeAdvanced(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a, b := f.rule(f.name("A-")), f.rule(f.name("B-"))
	b.PelicanConfig.Quality.TriggerOnUpstream5xx = true
	f.createRule(a, 1)
	f.createRule(b, 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.finish(old, until, "failed", "scheduling_disabled")
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	f.exec(`UPDATE scheduled_test_plans SET next_run_at=$2 WHERE id=$1`, old.ID, due)
	f.rename(account, f.name("B-001"))
	require.Equal(t, 1, f.sync())
	next := f.onlyPlan(account)
	require.NotNil(t, next.NextRunAt)
	require.True(t, due.Equal(*next.NextRunAt))
	require.Error(t, f.plans.TriggerQuality(f.ctx, next.ID), "a manual trigger cannot advance the inherited retest")

	next.TriggerSource = "upstream_5xx"
	now := due.Add(-time.Minute)
	claimed, err := f.plans.ClaimPelican(f.ctx, next, now, now.Add(15*time.Minute), due)
	require.NoError(t, err)
	require.False(t, claimed, "an upstream trigger cannot advance the inherited retest")
	until = due.Add(15 * time.Minute)
	claimed, err = f.plans.ClaimPelican(f.ctx, next, due, until, due.Add(time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	f.finish(next, until, "passed", "restored")
}

func TestQualityTemplateTransferredConfigEditsKeepOriginalScope(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	oldGroup := f.addTransferGroup(account, "A-target")
	a, b := f.rule(f.name("A-")), f.rule(f.name("B-"))
	a.ModelID, b.ModelID = "gpt-6-astra", "gpt-6.1-sol"
	a.PelicanConfig.QuestionKind, a.PelicanConfig.Prompt = "candy", service.CandyPrompt
	a.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionIsolateModels, ExpectedAnswer: "21", RemoveGroupIDs: []int64{oldGroup}, AutoRestore: true}
	b.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionRemoveModel, RemoveModels: []string{b.ModelID}}
	f.createRule(a, 1)
	b = f.createRule(b, 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	old.QualityModelOutcomes = map[string]string{a.ModelID: "failed"}
	f.finish(old, until, "failed", "groups_removed")
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	f.exec(`UPDATE scheduled_test_plans SET next_run_at=$2 WHERE id=$1`, old.ID, due)
	f.rename(account, f.name("B-001"))
	require.Equal(t, 1, f.sync())

	b.PelicanConfig.Quality.AutoRestore = true
	b.CronExpression = "*/5 * * * *"
	updated, err := f.svc.UpdateQualityTemplate(f.ctx, b)
	require.NoError(t, err)
	require.Equal(t, 1, updated.Updated)
	next := f.onlyPlan(account)
	require.NotNil(t, next.NextRunAt)
	require.True(t, due.Equal(*next.NextRunAt), "editing B cannot advance the inherited retest")
	next.PelicanConfig.Quality.RemoveModels = []string{"different-cooldown-target"}
	next, err = f.plans.Update(f.ctx, next)
	require.NoError(t, err)
	require.Equal(t, []string{"different-cooldown-target"}, next.PelicanConfig.Quality.RemoveModels)
	require.Equal(t, []string{a.ModelID}, qualityRestState(t, next.ID).IsolationModels)

	f.exec(`UPDATE scheduled_test_plans SET next_run_at=NOW()-interval '1 second' WHERE id=$1`, next.ID)
	probe, until := f.claim(next.ID)
	probe.QualityModelOutcomes = map[string]string{"different-cooldown-target": "passed"}
	f.finish(probe, until, "passed", "restored")
	require.Equal(t, 7, f.transferGroupPriority(account, oldGroup))
	restored, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	require.NotContains(t, restored.Extra, service.QualityModelIsolationKey)
}

func TestQualityTemplateTransferredRetestPreservesScheduleAndNewOverloadPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, cron          string
		oldDelay, restDelay time.Duration
		newMinutes          int
		pauseOld            bool
	}{
		{name: "short cron", cron: "*/5 * * * *", oldDelay: time.Hour, restDelay: 30 * time.Minute, newMinutes: 0},
		{name: "long cron and paused source", cron: "0 0 1 1 *", oldDelay: time.Hour, restDelay: 30 * time.Minute, newMinutes: 4320, pauseOld: true},
		{name: "rest deadline later", cron: "*/5 * * * *", oldDelay: 30 * time.Minute, restDelay: time.Hour, newMinutes: 23},
		{name: "already due", cron: "0 0 1 1 *", oldDelay: -time.Minute, restDelay: -2 * time.Minute, newMinutes: 23},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A-001")
			a, b := f.rule(f.name("A-")), f.rule(f.name("B-"))
			a.ModelID, b.ModelID = "gpt-6-astra", "gpt-6.1-sol"
			b.CronExpression = tc.cron
			b.PelicanConfig.Quality.OverloadRetestMinutes = &tc.newMinutes
			a = f.createRule(a, 1)
			f.createRule(b, 0)
			old, until := f.claim(f.onlyPlan(account).ID)
			f.finish(old, until, "overload", "scheduling_disabled")
			if tc.pauseOld {
				a.Enabled = false
				result, err := f.svc.UpdateQualityTemplate(f.ctx, a)
				require.NoError(t, err)
				require.Equal(t, 1, result.Updated)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			scheduled, deadline := now.Add(tc.oldDelay), now.Add(tc.restDelay)
			f.exec(`UPDATE scheduled_test_plans SET next_run_at=$2 WHERE id=$1`, old.ID, scheduled)
			f.exec(`UPDATE account_quality_states SET state=jsonb_set(state,'{retest_after}',to_jsonb($2::timestamptz)) WHERE plan_id=$1`, old.ID, deadline)
			f.rename(account, f.name("B-001"))
			require.Equal(t, 1, f.sync())
			next := f.onlyPlan(account)
			want := scheduled
			if deadline.After(want) {
				want = deadline
			}
			require.True(t, want.Equal(*next.NextRunAt))
			state := qualityRestState(t, next.ID)
			require.True(t, deadline.Equal(*state.RetestAfter))
			require.Equal(t, b.ModelID, state.StateProbeModel)
			restarted := NewScheduledTestPlanRepository(integrationDB)
			claimed, err := restarted.ClaimPelican(f.ctx, next, want.Add(-time.Microsecond), now.Add(15*time.Minute), want.Add(time.Hour))
			require.NoError(t, err)
			require.False(t, claimed)
			until = want.Add(15 * time.Minute)
			claimed, err = restarted.ClaimPelican(f.ctx, next, want, until, want.Add(time.Hour))
			require.NoError(t, err)
			require.True(t, claimed)
			require.Equal(t, b.ModelID, next.ModelID)
			require.Equal(t, b.ModelID, next.StateProbeRetestModel)
			f.finish(next, until, "overload", "already_quarantined")
			after := qualityRestState(t, next.ID)
			if tc.newMinutes == 0 {
				require.Nil(t, after.RetestAfter)
			} else {
				require.WithinDuration(t, time.Now().Add(time.Duration(tc.newMinutes)*time.Minute), *after.RetestAfter, 5*time.Second)
			}
		})
	}
}

func TestQualityTemplateTransferredRecoveryRequiresEligibleAccount(t *testing.T) {
	for _, tc := range []struct{ name, mutation, reason string }{
		{name: "error", mutation: `UPDATE accounts SET status='error' WHERE id=$1`, reason: "account_not_active"},
		{name: "expired", mutation: `UPDATE accounts SET expires_at=NOW()-interval '1 minute' WHERE id=$1`, reason: "account_expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A-001")
			f.createRule(f.rule(f.name("A-")), 1)
			f.createRule(f.rule(f.name("B-")), 0)
			old, until := f.claim(f.onlyPlan(account).ID)
			f.finish(old, until, "failed", "scheduling_disabled")
			next := f.transferRecoveryPlan(account, old.ID)
			f.exec(tc.mutation, account)
			before := f.accountSnapshot(account)
			probe, until := f.claim(next.ID)
			f.finish(probe, until, "passed", "restore_conflict")
			require.NotNil(t, probe.QualityRestoreDiagnostic)
			require.Equal(t, tc.reason, probe.QualityRestoreDiagnostic.Reason)
			require.JSONEq(t, before, f.accountSnapshot(account))
			require.Equal(t, "disable_scheduling", qualityRestState(t, next.ID).Action)
		})
	}
}

func TestQualityTemplateRenameDetachesActiveBPSWithoutRestoringSettings(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	f.exec(`INSERT INTO openai_excel_oauth_credentials(account_id,credentials_ciphertext) VALUES($1,'test-grant')`, account)
	a := f.rule(f.name("A-"))
	a.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionEnableBPS, AutoRestore: true,
		BPS: &service.QualityBPSPolicy{FailureThreshold: 1, AllModels: true}}
	a = f.createRule(a, 1)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.finish(old, until, "failed", "bps_enabled")
	f.rename(account, f.name("unmatched"))
	before := f.accountSnapshot(account)
	require.Zero(t, f.sync())
	require.Empty(t, f.template(a.ID).PlanIDs)
	require.Empty(t, f.accountPlans(account))
	require.JSONEq(t, before, f.accountSnapshot(account))
	var states int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM account_quality_states WHERE plan_id=$1`, old.ID).Scan(&states))
	require.Zero(t, states)
}

func TestQualityTemplateTransferredBPSUsesNewPassThreshold(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	f.exec(`INSERT INTO openai_excel_oauth_credentials(account_id,credentials_ciphertext) VALUES($1,'test-grant')`, account)
	a, b := f.rule(f.name("A-")), f.rule(f.name("B-"))
	a.ModelID, b.ModelID = "gpt-6-astra", "gpt-6.1-sol"
	for i, rule := range []*service.QualityRuleTemplate{a, b} {
		rule.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionEnableBPS, AutoRestore: true,
			BPS: &service.QualityBPSPolicy{FailureThreshold: 1, PassThreshold: 3 - i, AllModels: true}}
	}
	f.createRule(a, 1)
	f.createRule(b, 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.finish(old, until, "failed", "bps_enabled")
	old, until = f.claim(old.ID)
	f.finish(old, until, "passed", "restore_counted:1/3")
	next := f.transferRecoveryPlan(account, old.ID)
	probe, until := f.claim(next.ID)
	f.finish(probe, until, "passed", "restore_counted:1/2")
	held, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	require.Equal(t, true, held.Extra["openai_excel_bps"])
	probe, until = f.claim(next.ID)
	f.finish(probe, until, "passed", "restored")
	restored, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	require.NotContains(t, restored.Extra, "openai_excel_bps")
}
