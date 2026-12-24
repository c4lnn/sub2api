//go:build integration

package repository

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/accounttimer"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type qualityTemplateRenameFixture struct {
	t        *testing.T
	ctx      context.Context
	group    int64
	accounts service.AccountRepository
	plans    service.ScheduledTestPlanRepository
	repo     service.QualityRuleTemplateRepository
	svc      *service.ScheduledTestService
}

func newQualityTemplateRenameFixture(t *testing.T) *qualityTemplateRenameFixture {
	t.Helper()
	f := &qualityTemplateRenameFixture{
		t: t, ctx: context.Background(),
		accounts: NewAccountRepository(integrationEntClient, integrationDB, nil),
		plans:    NewScheduledTestPlanRepository(integrationDB),
		repo:     NewQualityRuleTemplateRepository(integrationEntClient, integrationDB),
	}
	f.svc = service.ProvideScheduledTestService(f.plans, NewScheduledTestResultRepository(integrationDB), f.repo, nil)
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO groups(name,platform) VALUES($1,'openai') RETURNING id`,
		fmt.Sprintf("quality-rename-%d", time.Now().UnixNano())).Scan(&f.group))
	t.Cleanup(func() { f.exec(`DELETE FROM groups WHERE id=$1`, f.group) })
	return f
}

func (f *qualityTemplateRenameFixture) exec(query string, args ...any) {
	f.t.Helper()
	_, err := integrationDB.ExecContext(f.ctx, query, args...)
	require.NoError(f.t, err)
}

func (f *qualityTemplateRenameFixture) name(suffix string) string {
	return fmt.Sprintf("quality-rename-%d-%s", f.group, suffix)
}

func (f *qualityTemplateRenameFixture) addAccount(suffix string) int64 {
	f.t.Helper()
	var id int64
	require.NoError(f.t, integrationDB.QueryRow(`INSERT INTO accounts(name,platform,type,status,schedulable,extra)
 VALUES($1,'openai','oauth','active',TRUE,'{}'::jsonb) RETURNING id`, f.name(suffix)).Scan(&id))
	f.t.Cleanup(func() {
		f.exec(`DELETE FROM scheduler_outbox WHERE account_id=$1`, id)
		f.exec(`DELETE FROM accounts WHERE id=$1`, id)
	})
	f.exec(`INSERT INTO account_groups(account_id,group_id,priority) VALUES($1,$2,1)`, id, f.group)
	return id
}

func (f *qualityTemplateRenameFixture) rule(search string) *service.QualityRuleTemplate {
	return &service.QualityRuleTemplate{
		AccountFilter:  service.QualityRuleAccountFilter{Group: strconv.FormatInt(f.group, 10), Search: search},
		ModelID:        "gpt-test",
		CronExpression: "*/30 * * * *",
		Enabled:        true,
		PelicanConfig: &service.PelicanTestConfig{QuestionKind: service.OpenAICodexStateProbeQuestionKind, ReasoningEffort: "medium", ParallelCount: 1,
			Quality: &service.QualityPolicy{Action: "disable_scheduling", AutoRestore: true}},
	}
}

func (f *qualityTemplateRenameFixture) createRule(rule *service.QualityRuleTemplate, want int) *service.QualityRuleTemplate {
	f.t.Helper()
	saved, created, err := f.svc.CreateQualityTemplate(f.ctx, rule)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { f.exec(`DELETE FROM quality_rule_templates WHERE id=$1`, saved.ID) })
	require.Equal(f.t, want, created)
	return saved
}

func (f *qualityTemplateRenameFixture) template(id int64) *service.QualityRuleTemplate {
	f.t.Helper()
	template, err := f.repo.Get(f.ctx, id)
	require.NoError(f.t, err)
	return template
}

func (f *qualityTemplateRenameFixture) accountPlans(id int64) []*service.ScheduledTestPlan {
	f.t.Helper()
	plans, err := f.plans.ListByAccountID(f.ctx, id)
	require.NoError(f.t, err)
	return plans
}

func (f *qualityTemplateRenameFixture) onlyPlan(id int64) *service.ScheduledTestPlan {
	f.t.Helper()
	plans := f.accountPlans(id)
	require.Len(f.t, plans, 1)
	return plans[0]
}

func (f *qualityTemplateRenameFixture) rename(id int64, name string) {
	f.t.Helper()
	f.exec(`UPDATE accounts SET name=$2 WHERE id=$1`, id, name)
}

func (f *qualityTemplateRenameFixture) sync() int {
	f.t.Helper()
	created, err := f.svc.SyncQualityTemplates(f.ctx)
	require.NoError(f.t, err)
	return created
}

func (f *qualityTemplateRenameFixture) claim(planID int64) (*service.ScheduledTestPlan, time.Time) {
	f.t.Helper()
	require.NoError(f.t, f.plans.TriggerQuality(f.ctx, planID))
	plan, err := f.plans.GetByID(f.ctx, planID)
	require.NoError(f.t, err)
	now := time.Now().Add(time.Second).Truncate(time.Microsecond)
	until := now.Add(15 * time.Minute)
	claimed, err := f.plans.ClaimPelican(f.ctx, plan, now, until, now.Add(time.Hour))
	require.NoError(f.t, err)
	require.True(f.t, claimed)
	return plan, until
}

func (f *qualityTemplateRenameFixture) finish(plan *service.ScheduledTestPlan, until time.Time, outcome, want string) {
	f.t.Helper()
	action, err := f.plans.ApplyQualityOutcome(f.ctx, plan, until, outcome)
	require.NoError(f.t, err)
	require.Equal(f.t, want, action)
	require.NoError(f.t, f.plans.FinishPelican(f.ctx, plan.ID, until, time.Now()))
}

func (f *qualityTemplateRenameFixture) accountSnapshot(account int64) string {
	f.t.Helper()
	var snapshot string
	require.NoError(f.t, integrationDB.QueryRow(`SELECT jsonb_build_object('account',to_jsonb(a),
 'groups',(SELECT jsonb_agg(to_jsonb(g) ORDER BY g.group_id) FROM account_groups g WHERE account_id=a.id))::text
 FROM accounts a WHERE a.id=$1`, account).Scan(&snapshot))
	return snapshot
}

func TestQualityRuleTemplateRenameTransfersToLatestMatchingRule(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a := f.rule(f.name("A-"))
	b := f.rule(f.name("B-"))
	c := f.rule(f.name("C-"))
	a.ModelID, b.ModelID, c.ModelID = "a-model", "b-model", "c-model"
	f.createRule(a, 1)
	bTemplate := f.createRule(b, 0)
	cTemplate := f.createRule(c, 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.rename(account, f.name("B-001"))
	require.Zero(t, f.sync())
	f.rename(account, f.name("C-001"))
	require.Zero(t, f.sync())
	f.finish(old, until, "failed", "scheduling_disabled")
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	f.exec(`UPDATE scheduled_test_plans SET next_run_at=$2 WHERE id=$1`, old.ID, due)
	require.Equal(t, 1, f.sync())
	next := f.onlyPlan(account)
	require.NotEqual(t, old.ID, next.ID)
	require.Empty(t, f.template(bTemplate.ID).PlanIDs)
	require.Equal(t, []int64{next.ID}, f.template(cTemplate.ID).PlanIDs)
	require.Equal(t, c.ModelID, next.ModelID)
	require.Equal(t, due, *next.NextRunAt)
	require.Equal(t, "disable_scheduling", qualityRestState(t, next.ID).Action)
}

func TestQualityRuleTemplateRenameBackRetainsLeasedRecovery(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a := f.createRule(f.rule(f.name("A-")), 1)
	b := f.createRule(f.rule(f.name("B-")), 0)
	plan, until := f.claim(f.onlyPlan(account).ID)
	f.rename(account, f.name("B-001"))
	require.Zero(t, f.sync())
	f.finish(plan, until, "overload", "scheduling_disabled")
	state := qualityRestState(t, plan.ID)
	resting := f.onlyPlan(account)
	f.rename(account, f.name("A-001"))
	for range 2 {
		require.Zero(t, f.sync())
		require.Equal(t, resting, f.onlyPlan(account))
		require.Equal(t, state, qualityRestState(t, plan.ID))
		require.Equal(t, []int64{plan.ID}, f.template(a.ID).PlanIDs)
		require.Empty(t, f.template(b.ID).PlanIDs)
	}
}

func TestQualityRuleTemplateRenameReassignsPlan(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account, sibling := f.addAccount("A-001"), f.addAccount("A-002")
	a := f.createRule(f.rule(f.name("A-")), 2)
	old, siblingPlan := f.onlyPlan(account), f.onlyPlan(sibling)
	first := f.rule(f.name("B-"))
	first.CronExpression = "17 4 * * *"
	b := f.createRule(first, 0)
	later := f.createRule(f.rule(f.name("B-")), 0)
	independent, err := f.plans.Create(f.ctx, &service.ScheduledTestPlan{AccountID: account, ModelID: "gpt-test", CronExpression: "0 * * * *",
		Enabled: true, MaxResults: 10, PelicanConfig: &service.PelicanTestConfig{Quality: &service.QualityPolicy{Action: service.QualityActionObserveOnly}}})
	require.NoError(t, err)

	f.exec(`UPDATE accounts SET schedulable=FALSE, concurrency=12, extra='{"model_rate_limits":{"native":{"reason":"manual"}}}' WHERE id=$1`, account)
	f.exec(`INSERT INTO account_quality_states(plan_id,state) VALUES($1,'{"failure_streak":2,"retest_after":"2000-01-01T00:00:00Z","retest_reason":"overload"}')`, old.ID)
	f.exec(`INSERT INTO scheduled_test_results(plan_id,response_text) VALUES($1,'old history')`, old.ID)
	f.rename(account, f.name("B-001"))
	before := f.accountSnapshot(account)
	require.Equal(t, 1, f.sync())
	require.Zero(t, f.sync())
	require.Equal(t, []int64{siblingPlan.ID}, f.template(a.ID).PlanIDs)
	require.Empty(t, f.template(later.ID).PlanIDs)
	planIDs := f.template(b.ID).PlanIDs
	require.Len(t, planIDs, 1)
	plan, err := f.plans.GetByID(f.ctx, planIDs[0])
	require.NoError(t, err)
	require.NotEqual(t, old.ID, plan.ID)
	require.Equal(t, account, plan.AccountID)
	require.Equal(t, "17 4 * * *", plan.CronExpression)
	require.NotNil(t, plan.NextRunAt)
	require.Equal(t, 4, plan.NextRunAt.UTC().Hour())
	require.Equal(t, 17, plan.NextRunAt.UTC().Minute())
	require.Nil(t, plan.LastRunAt)
	require.Len(t, f.accountPlans(account), 2)
	kept, err := f.plans.GetByID(f.ctx, independent.ID)
	require.NoError(t, err)
	require.Equal(t, independent, kept)
	_, err = f.plans.GetByID(f.ctx, old.ID)
	require.Error(t, err)
	var history int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM scheduled_test_results WHERE plan_id=$1`, old.ID).Scan(&history))
	require.Zero(t, history)
	require.JSONEq(t, before, f.accountSnapshot(account))
}

func TestQualityRuleTemplateRenameRespectsAssignmentBoundaries(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	noTarget, handDeleted := f.addAccount("A-001"), f.addAccount("A-002")
	unsupported := f.addAccount("A-003")
	a := f.createRule(f.rule(f.name("A-")), 3)
	old := f.onlyPlan(noTarget)
	require.NoError(t, f.svc.DeletePlan(f.ctx, f.onlyPlan(handDeleted).ID))

	disabledRule := f.rule(f.name("B-"))
	disabledRule.Enabled = false
	f.createRule(disabledRule, 0)
	c := f.createRule(f.rule(f.name("C-")), 0)
	occupied := f.addAccount("C-occupied")
	manual, err := f.plans.Create(f.ctx, &service.ScheduledTestPlan{AccountID: occupied, ModelID: "gpt-test", CronExpression: "0 * * * *",
		Enabled: true, MaxResults: 10, PelicanConfig: &service.PelicanTestConfig{Quality: &service.QualityPolicy{Action: "disable_scheduling"}}})
	require.NoError(t, err)

	f.rename(noTarget, f.name("B-001"))
	f.rename(handDeleted, f.name("B-002"))
	f.exec(`UPDATE accounts SET name=$2, type='apikey' WHERE id=$1`, unsupported, f.name("C-003"))
	require.Zero(t, f.sync())
	require.Empty(t, f.accountPlans(noTarget))
	require.Empty(t, f.accountPlans(unsupported))
	require.Empty(t, f.template(c.ID).PlanIDs)
	require.Equal(t, manual.ID, f.onlyPlan(occupied).ID)

	f.rename(noTarget, f.name("A-001"))
	f.rename(handDeleted, f.name("A-002"))
	require.Equal(t, 1, f.sync())
	require.NotEqual(t, old.ID, f.onlyPlan(noTarget).ID)
	require.Equal(t, []int64{f.onlyPlan(noTarget).ID}, f.template(a.ID).PlanIDs)
	require.Empty(t, f.accountPlans(handDeleted))
}

func TestQualityRuleTemplateRenameDetachesUnmatchedOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, state, liveField, reason string
	}{
		{name: "scheduling", state: `{"action":"disable_scheduling"}`},
		{name: "groups", state: `{"action":"remove_groups"}`},
		{name: "bps", state: `{"action":"enable_bps"}`},
		{name: "isolated models", state: `{"models":{}}`},
		{name: "model cooldown", state: `{"model_applied":{"gpt-test":{}}}`},
		{name: "concurrency recovery", state: `{"recovery_target":20}`},
		{name: "live isolation", liveField: "quality_model_isolation"},
		{name: "live cooldown", liveField: "model_rate_limits"},
		{name: "another rule's cooldown", liveField: "model_rate_limits", reason: "quality_rule:999999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A-001")
			template := f.createRule(f.rule(f.name("A-")), 1)
			plan := f.onlyPlan(account)
			if tc.state != "" {
				f.exec(`INSERT INTO account_quality_states(plan_id,state) VALUES($1,$2::jsonb)`, plan.ID, tc.state)
			}
			if tc.liveField != "" {
				reason := tc.reason
				if reason == "" {
					reason = fmt.Sprintf("quality_rule:%d", plan.ID)
				}
				f.exec(`UPDATE accounts SET extra=jsonb_build_object($2::text,jsonb_build_object('old-alias',jsonb_build_object('reason',$3::text))) WHERE id=$1`,
					account, tc.liveField, reason)
			}
			f.rename(account, f.name("unmatched"))
			var status string
			var schedulable bool
			var concurrency int
			var groups []byte
			require.NoError(t, integrationDB.QueryRow(`SELECT status,schedulable,concurrency,
			 COALESCE((SELECT jsonb_agg(to_jsonb(g) ORDER BY g.group_id)::text FROM account_groups g WHERE g.account_id=a.id),'[]')
			 FROM accounts a WHERE id=$1`, account).Scan(&status, &schedulable, &concurrency, &groups))
			require.Zero(t, f.sync())
			require.Empty(t, f.template(template.ID).PlanIDs)
			require.Empty(t, f.accountPlans(account))
			var states int
			require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM account_quality_states WHERE plan_id=$1`, plan.ID).Scan(&states))
			require.Zero(t, states)
			var currentStatus string
			var currentSchedulable bool
			var currentConcurrency int
			var currentGroups []byte
			require.NoError(t, integrationDB.QueryRow(`SELECT status,schedulable,concurrency,
			 COALESCE((SELECT jsonb_agg(to_jsonb(g) ORDER BY g.group_id)::text FROM account_groups g WHERE g.account_id=a.id),'[]')
			 FROM accounts a WHERE id=$1`, account).Scan(&currentStatus, &currentSchedulable, &currentConcurrency, &currentGroups))
			require.Equal(t, status, currentStatus)
			require.Equal(t, schedulable, currentSchedulable)
			require.Equal(t, concurrency, currentConcurrency)
			require.JSONEq(t, string(groups), string(currentGroups))
			if tc.liveField != "" {
				wantReason := tc.reason
				if wantReason == "" {
					wantReason = service.QualityModelManualHoldReason
				}
				var reason string
				require.NoError(t, integrationDB.QueryRow(`SELECT extra->$2::text->'old-alias'->>'reason' FROM accounts WHERE id=$1`, account, tc.liveField).Scan(&reason))
				require.Equal(t, wantReason, reason)
			}
		})
	}
}

func TestQualityRuleTemplateRenameDetachesRestingActionWithoutTarget(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a := f.createRule(f.rule(f.name("A-")), 1)
	b := f.rule(f.name("B-"))
	b.Enabled = false
	f.createRule(b, 0)
	c := f.createRule(f.rule(f.name("C-")), 0)
	plan, until := f.claim(f.onlyPlan(account).ID)
	f.rename(account, f.name("B-001"))
	require.Zero(t, f.sync(), "an active lease can still apply a result")
	require.Equal(t, plan.ID, f.onlyPlan(account).ID)
	f.finish(plan, until, "overload", "scheduling_disabled")
	state := qualityRestState(t, plan.ID)
	require.NotNil(t, state.RetestAfter)
	require.Zero(t, f.sync(), "B is disabled, so A must detach without waiting for its retest")
	require.Empty(t, f.template(a.ID).PlanIDs)
	require.Empty(t, f.accountPlans(account))
	f.rename(account, f.name("C-001"))
	require.Equal(t, 1, f.sync(), "the unmatched resting plan is removed and C receives a fresh plan")
	fresh := f.onlyPlan(account)
	require.NotEqual(t, plan.ID, fresh.ID)
	require.Equal(t, []int64{fresh.ID}, f.template(c.ID).PlanIDs)
	require.Empty(t, f.template(a.ID).PlanIDs)
	var states int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM account_quality_states WHERE plan_id=$1`, fresh.ID).Scan(&states))
	require.Zero(t, states, "no disposition transfers after the account first has no matching target")
	accountRecord, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	require.False(t, accountRecord.Schedulable, "detaching preserves the account's current disabled state")
}

func TestQualityRuleTemplateRenameTransfersDespiteManualSchedulingIntent(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a := f.createRule(f.rule(f.name("A-")), 1)
	b := f.createRule(f.rule(f.name("B-")), 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.finish(old, until, "failed", "scheduling_disabled")
	f.rename(account, f.name("B-001"))
	require.Equal(t, 1, f.sync())
	next := f.onlyPlan(account)
	require.NotEqual(t, old.ID, next.ID)
	require.Empty(t, f.template(a.ID).PlanIDs)
	require.Equal(t, []int64{next.ID}, f.template(b.ID).PlanIDs)
	state := qualityRestState(t, next.ID)
	require.Equal(t, "disable_scheduling", state.Action)
	require.NotNil(t, state.RecoveryConfig)
	require.NoError(t, f.accounts.SetSchedulable(accounttimer.WithManualIntent(f.ctx, 1), account, false))
	require.Zero(t, f.sync())
	require.Equal(t, next.ID, f.onlyPlan(account).ID)
	held, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	require.False(t, held.Schedulable, "the administrator retains control of scheduling")
}

func TestQualityRuleTemplateRenameDetachesErrorAccountWithoutTarget(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	template := f.createRule(f.rule(f.name("A-")), 1)
	target := f.rule(f.name("B-"))
	target.AccountFilter.Statuses = []string{service.StatusActive}
	f.createRule(target, 0)
	plan, until := f.claim(f.onlyPlan(account).ID)
	f.finish(plan, until, "failed", "scheduling_disabled")
	f.exec(`UPDATE accounts SET status='error' WHERE id=$1`, account)
	f.rename(account, f.name("B-001"))
	before := f.accountSnapshot(account)
	require.Zero(t, f.sync())
	require.Empty(t, f.template(template.ID).PlanIDs)
	require.Empty(t, f.accountPlans(account))
	require.JSONEq(t, before, f.accountSnapshot(account))
	var stateCount int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM account_quality_states WHERE plan_id=$1`, plan.ID).Scan(&stateCount))
	require.Zero(t, stateCount)
	var status string
	var schedulable bool
	require.NoError(t, integrationDB.QueryRow(`SELECT status,schedulable FROM accounts WHERE id=$1`, account).Scan(&status, &schedulable))
	require.Equal(t, service.StatusError, status)
	require.False(t, schedulable)
}

func TestQualityRuleTemplateRenameExpiredLeaseCannotApply(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	f.createRule(f.rule(f.name("A-")), 1)
	plan, _ := f.claim(f.onlyPlan(account).ID)
	f.rename(account, f.name("unmatched"))
	var expired time.Time
	require.NoError(t, integrationDB.QueryRow(`UPDATE scheduled_test_plans SET running_until=NOW()-interval '1 second' WHERE id=$1 RETURNING running_until`, plan.ID).Scan(&expired))
	before := f.accountSnapshot(account)
	for range 2 {
		action, err := f.plans.ApplyQualityOutcome(f.ctx, plan, expired, "failed")
		require.NoError(t, err)
		require.Equal(t, "stale_run", action)
		require.Zero(t, f.sync())
		require.Empty(t, f.accountPlans(account))
		require.JSONEq(t, before, f.accountSnapshot(account))
	}
}

func TestQualityRuleTemplateRenameDeletionIsAtomic(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a := f.createRule(f.rule(f.name("A-")), 1)
	oldPlanID := f.onlyPlan(account).ID
	f.rename(account, f.name("unmatched"))
	f.exec(fmt.Sprintf(`CREATE FUNCTION test_reject_quality_rename_unlink() RETURNS TRIGGER LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'test rejects unlink'; END; $$;
 CREATE TRIGGER test_reject_quality_rename_unlink BEFORE DELETE ON quality_rule_template_accounts FOR EACH ROW
 WHEN (OLD.template_id=%d AND OLD.account_id=%d) EXECUTE FUNCTION test_reject_quality_rename_unlink()`, a.ID, account))
	drop := func() {
		f.exec(`DROP TRIGGER IF EXISTS test_reject_quality_rename_unlink ON quality_rule_template_accounts;
 DROP FUNCTION IF EXISTS test_reject_quality_rename_unlink()`)
	}
	t.Cleanup(drop)
	_, err := f.svc.SyncQualityTemplates(f.ctx)
	require.ErrorContains(t, err, "test rejects unlink")
	require.Equal(t, []int64{oldPlanID}, f.template(a.ID).PlanIDs)
	require.Equal(t, oldPlanID, f.onlyPlan(account).ID)
	drop()
	require.Zero(t, f.sync())
	require.Empty(t, f.template(a.ID).PlanIDs)
	require.Empty(t, f.accountPlans(account))
}

func TestQualityRuleTemplateRenameUnreadableOwnershipRollsBack(t *testing.T) {
	for _, field := range []string{service.QualityModelIsolationKey, "model_rate_limits"} {
		t.Run(field, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A-001")
			template := f.createRule(f.rule(f.name("A-")), 1)
			plan := f.onlyPlan(account)
			f.exec(`UPDATE accounts SET extra=jsonb_build_object($2::text,'[]'::jsonb) WHERE id=$1`, account, field)
			f.rename(account, f.name("unmatched"))
			before := f.accountSnapshot(account)
			_, err := f.svc.SyncQualityTemplates(f.ctx)
			require.ErrorContains(t, err, "decode account "+field)
			require.Equal(t, []int64{plan.ID}, f.template(template.ID).PlanIDs)
			require.Equal(t, plan.ID, f.onlyPlan(account).ID)
			require.JSONEq(t, before, f.accountSnapshot(account))
			f.exec(`UPDATE accounts SET extra='{}'::jsonb WHERE id=$1`, account)
			require.Zero(t, f.sync())
			require.Empty(t, f.accountPlans(account))
		})
	}
}

func TestQualityRuleTemplateRenameTransferRollsBackAndConcurrentRetryIsUnique(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	account := f.addAccount("A-001")
	a := f.rule(f.name("A-"))
	a.PelicanConfig.Quality = &service.QualityPolicy{Action: service.QualityActionRemoveModel, RemoveModels: []string{a.ModelID}, AutoRestore: true}
	a = f.createRule(a, 1)
	b := f.createRule(f.rule(f.name("B-")), 0)
	old, until := f.claim(f.onlyPlan(account).ID)
	f.finish(old, until, "failed", "models_cooled")
	f.rename(account, f.name("B-001"))
	before := f.accountSnapshot(account)
	state := qualityRestState(t, old.ID)
	f.exec(fmt.Sprintf(`CREATE FUNCTION test_reject_quality_transfer_state() RETURNS TRIGGER LANGUAGE plpgsql AS $$
 BEGIN
 IF NEW.plan_id<>%d AND EXISTS(SELECT 1 FROM scheduled_test_plans WHERE id=NEW.plan_id AND account_id=%d) THEN
 RAISE EXCEPTION 'test rejects transferred state';
 END IF;
 RETURN NEW;
 END; $$;
 CREATE TRIGGER test_reject_quality_transfer_state BEFORE INSERT ON account_quality_states
 FOR EACH ROW EXECUTE FUNCTION test_reject_quality_transfer_state()`, old.ID, account))
	drop := func() {
		f.exec(`DROP TRIGGER IF EXISTS test_reject_quality_transfer_state ON account_quality_states;
 DROP FUNCTION IF EXISTS test_reject_quality_transfer_state()`)
	}
	t.Cleanup(drop)
	_, err := f.svc.SyncQualityTemplates(f.ctx)
	require.ErrorContains(t, err, "test rejects transferred state")
	require.Equal(t, []int64{old.ID}, f.template(a.ID).PlanIDs)
	require.Empty(t, f.template(b.ID).PlanIDs)
	require.Equal(t, old.ID, f.onlyPlan(account).ID)
	require.Equal(t, state, qualityRestState(t, old.ID))
	require.JSONEq(t, before, f.accountSnapshot(account))
	drop()
	type syncResult struct {
		created int
		err     error
	}
	results := make(chan syncResult, 2)
	for range 2 {
		go func() {
			created, err := f.svc.SyncQualityTemplates(f.ctx)
			results <- syncResult{created, err}
		}()
	}
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Equal(t, 1, first.created+second.created)
	next := f.onlyPlan(account)
	require.NotEqual(t, old.ID, next.ID)
	require.Empty(t, f.template(a.ID).PlanIDs)
	require.Equal(t, []int64{next.ID}, f.template(b.ID).PlanIDs)
	live, err := f.accounts.GetByID(f.ctx, account)
	require.NoError(t, err)
	limits, ok := live.Extra["model_rate_limits"].(map[string]any)
	require.True(t, ok)
	entry, ok := limits[a.ModelID].(map[string]any)
	require.True(t, ok)
	require.Equal(t, fmt.Sprintf("quality_rule:%d", next.ID), entry["reason"])
	require.Zero(t, f.sync())
	action, err := f.plans.ApplyQualityOutcome(f.ctx, old, until, "passed")
	require.NoError(t, err)
	require.Equal(t, "stale_run", action)
	require.Equal(t, "remove_models", qualityRestState(t, next.ID).Action)
}

func TestQualityRuleTemplateRenameRejectsStaleAssignment(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	template := f.createRule(f.rule(f.name("A-")), 0)
	account := f.addAccount("A-001")
	candidates, err := f.repo.MatchingAccounts(f.ctx, template.AccountFilter)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	f.rename(account, f.name("B-001"))
	_, err = f.repo.CreateLinkedPlan(f.ctx, template, &service.ScheduledTestPlan{AccountID: candidates[0].ID, ModelID: template.ModelID,
		CronExpression: template.CronExpression, Enabled: true, MaxResults: template.MaxResults, PelicanConfig: template.PelicanConfig})
	require.ErrorIs(t, err, service.ErrQualityTemplateSkipped)
	require.Empty(t, f.accountPlans(account))

	f.rename(account, f.name("A-001"))
	type syncResult struct {
		created int
		err     error
	}
	results := make(chan syncResult, 2)
	for range 2 {
		go func() {
			created, err := f.svc.SyncQualityTemplates(f.ctx)
			results <- syncResult{created, err}
		}()
	}
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Equal(t, 1, first.created+second.created)
	require.Equal(t, []int64{f.onlyPlan(account).ID}, f.template(template.ID).PlanIDs)
	require.Zero(t, f.sync())
}
