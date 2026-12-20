//go:build integration

package repository

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestQualityRuleTemplateFollowsGroupAccounts(t *testing.T) {
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	var group, otherGroup int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `INSERT INTO groups(name,platform) VALUES($1,'openai') RETURNING id`, fmt.Sprintf("quality-template-%d", suffix)).Scan(&group))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `INSERT INTO groups(name,platform) VALUES($1,'openai') RETURNING id`, fmt.Sprintf("quality-template-other-%d", suffix)).Scan(&otherGroup))
	var accounts []int64
	addAccount := func(inGroup int64, status string) int64 {
		var id int64
		require.NoError(t, integrationDB.QueryRowContext(ctx, `INSERT INTO accounts(name,platform,type,status,schedulable,extra) VALUES($1,'openai','oauth',$2,true,'{}'::jsonb) RETURNING id`,
			fmt.Sprintf("quality-template-%d-%d", suffix, len(accounts)), status).Scan(&id))
		_, err := integrationDB.ExecContext(ctx, `INSERT INTO account_groups(account_id,group_id,priority) VALUES($1,$2,1)`, id, inGroup)
		require.NoError(t, err)
		accounts = append(accounts, id)
		return id
	}
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM quality_rule_templates WHERE account_filter->>'group' = $1`, strconv.FormatInt(group, 10))
		for _, id := range accounts {
			_, _ = integrationDB.ExecContext(ctx, `DELETE FROM scheduler_outbox WHERE account_id=$1`, id)
			_, _ = integrationDB.ExecContext(ctx, `DELETE FROM scheduled_test_plans WHERE account_id=$1`, id)
			_, _ = integrationDB.ExecContext(ctx, `DELETE FROM account_groups WHERE account_id=$1`, id)
			_, _ = integrationDB.ExecContext(ctx, `DELETE FROM accounts WHERE id=$1`, id)
		}
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM groups WHERE id IN ($1, $2)`, group, otherGroup)
	})
	first := addAccount(group, service.StatusActive)
	disabled := addAccount(group, service.StatusDisabled)
	outside := addAccount(otherGroup, service.StatusActive)

	plans := NewScheduledTestPlanRepository(integrationDB)
	templates := NewQualityRuleTemplateRepository(integrationEntClient, integrationDB)
	svc := service.ProvideScheduledTestService(plans, NewScheduledTestResultRepository(integrationDB), templates, nil)
	countPlans := func(accountID int64) int {
		var n int
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM scheduled_test_plans WHERE account_id=$1`, accountID).Scan(&n))
		return n
	}

	template, created, err := svc.CreateQualityTemplate(ctx, &service.QualityRuleTemplate{
		AccountFilter:  service.QualityRuleAccountFilter{Group: strconv.FormatInt(group, 10), Statuses: []string{"active"}},
		ModelID:        "gpt-test",
		CronExpression: "*/30 * * * *",
		Enabled:        true,
		PelicanConfig: &service.PelicanTestConfig{QuestionKind: service.OpenAICodexStateProbeQuestionKind, ReasoningEffort: "medium", ParallelCount: 1,
			Quality: &service.QualityPolicy{Action: "disable_scheduling", AutoRestore: true}},
	})
	require.NoError(t, err)
	require.Equal(t, 1, created)
	require.Len(t, template.PlanIDs, 1)
	require.NotNil(t, template.LastSyncedAt)
	require.Equal(t, 1, countPlans(first))
	require.Zero(t, countPlans(disabled), "status filter excludes disabled accounts")
	require.Zero(t, countPlans(outside), "group filter excludes other groups")

	// A new account in the group and a re-enabled one are both covered on the next sync.
	joined := addAccount(group, service.StatusActive)
	_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET status='active' WHERE id=$1`, disabled)
	require.NoError(t, err)
	added, err := svc.SyncQualityTemplates(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, added)
	require.Equal(t, 1, countPlans(joined))
	require.Equal(t, 1, countPlans(disabled))
	added, err = svc.SyncQualityTemplates(ctx)
	require.NoError(t, err)
	require.Zero(t, added, "sync is idempotent")

	// A hand-deleted rule is not recreated; its link row stays with plan_id cleared.
	joinedPlans, err := plans.ListByAccountID(ctx, joined)
	require.NoError(t, err)
	require.NoError(t, svc.DeletePlan(ctx, joinedPlans[0].ID))
	_, err = svc.SyncQualityTemplates(ctx)
	require.NoError(t, err)
	require.Zero(t, countPlans(joined))
	var cleared int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM quality_rule_template_accounts WHERE template_id=$1 AND account_id=$2 AND plan_id IS NULL`, template.ID, joined).Scan(&cleared))
	require.Equal(t, 1, cleared)

	// A sync holding an older template version writes nothing.
	stale, err := templates.Get(ctx, template.ID)
	require.NoError(t, err)
	latest := *stale
	latest.CronExpression = "0 * * * *"
	result, err := svc.UpdateQualityTemplate(ctx, &latest)
	require.NoError(t, err)
	require.Equal(t, 2, result.Updated)
	require.Zero(t, result.Failed)
	late := addAccount(group, service.StatusActive)
	_, err = templates.CreateLinkedPlan(ctx, stale, &service.ScheduledTestPlan{AccountID: late, ModelID: "gpt-test", CronExpression: "*/30 * * * *", Enabled: true, MaxResults: 100, PelicanConfig: stale.PelicanConfig})
	require.ErrorIs(t, err, service.ErrQualityTemplateSkipped)
	require.Zero(t, countPlans(late))
	firstPlans, err := plans.ListByAccountID(ctx, first)
	require.NoError(t, err)
	require.Equal(t, "0 * * * *", firstPlans[0].CronExpression)

	// Deleting the group rule can take its rules with it.
	deleted, err := svc.DeleteQualityTemplate(ctx, template.ID, true)
	require.NoError(t, err)
	require.Equal(t, 2, deleted)
	require.Zero(t, countPlans(first))
	require.Zero(t, countPlans(disabled))
	_, err = templates.Get(ctx, template.ID)
	require.ErrorIs(t, err, service.ErrQualityTemplateNotFound)
}

func TestQualityRuleTemplateRenameMigrationPreservesExistingLinks(t *testing.T) {
	tx := testTx(t)
	_, err := tx.Exec(`CREATE SCHEMA quality_rename_upgrade;
 SET LOCAL search_path=quality_rename_upgrade;
 CREATE TABLE accounts (id BIGINT PRIMARY KEY, name TEXT NOT NULL);
 CREATE TABLE scheduled_test_plans (id BIGINT PRIMARY KEY REFERENCES accounts(id));`)
	require.NoError(t, err)
	original, err := migrations.FS.ReadFile("260_quality_rule_templates.sql")
	require.NoError(t, err)
	_, err = tx.Exec(string(original))
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO accounts VALUES (1,'B-001');
 INSERT INTO scheduled_test_plans VALUES (1);
 INSERT INTO quality_rule_templates(id, account_filter, cron_expression, pelican_config) VALUES (1,'{"search":"A-"}','0 * * * *','{}');
 INSERT INTO quality_rule_template_accounts(template_id, account_id, plan_id) VALUES (1,1,1);`)
	require.NoError(t, err)
	migration, err := migrations.FS.ReadFile("435_quality_template_account_rename.sql")
	require.NoError(t, err)
	_, err = tx.Exec(string(migration))
	require.NoError(t, err)
	var planID int64
	var pending bool
	require.NoError(t, tx.QueryRow(`SELECT plan_id,name_reconcile_pending FROM quality_rule_template_accounts
 WHERE template_id=1 AND account_id=1`).Scan(&planID, &pending))
	require.EqualValues(t, 1, planID)
	require.False(t, pending)
}

func TestQualityRuleTemplateRenameTracking(t *testing.T) {
	f := newQualityTemplateRenameFixture(t)
	a := f.addAccount("A-1")
	b := f.addAccount("A-2")
	c := f.addAccount("A-3")
	old := f.createRule(f.rule(f.name("A-")), 3)
	oldA, oldB, oldC := f.onlyPlan(a), f.onlyPlan(b), f.onlyPlan(c)

	// A pre-existing association can become unmatched without a rename.
	// Saving the template and ordinary account edits must keep those plans.
	old.AccountFilter.Search = f.name("unmatched-")
	updated, err := f.svc.UpdateQualityTemplate(f.ctx, old)
	require.NoError(t, err)
	require.Equal(t, 3, updated.Updated)
	account, err := f.accounts.GetByID(f.ctx, a)
	require.NoError(t, err)
	require.NoError(t, f.accounts.Update(f.ctx, account))
	disabled := service.StatusDisabled
	_, err = f.accounts.BulkUpdate(f.ctx, []int64{b}, service.AccountBulkUpdate{Status: &disabled})
	require.NoError(t, err)

	tx, err := integrationEntClient.Tx(f.ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	rolledBack := f.name("rolled-back")
	_, err = f.accounts.BulkUpdate(dbent.NewTxContext(f.ctx, tx), []int64{c}, service.AccountBulkUpdate{Name: &rolledBack})
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.Zero(t, f.sync())
	require.Equal(t, oldA.ID, f.onlyPlan(a).ID)
	require.Equal(t, oldB.ID, f.onlyPlan(b).ID)
	require.Equal(t, oldC.ID, f.onlyPlan(c).ID)

	newRule := f.createRule(f.rule(f.name("B-")), 0)
	account.Name = f.name("B-1")
	require.NoError(t, f.accounts.Update(f.ctx, account))
	newName := f.name("B-bulk")
	count, err := f.accounts.BulkUpdate(f.ctx, []int64{b, c}, service.AccountBulkUpdate{Name: &newName})
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	require.Equal(t, 3, f.sync())
	require.ElementsMatch(t, []int64{f.onlyPlan(a).ID, f.onlyPlan(b).ID, f.onlyPlan(c).ID}, f.template(newRule.ID).PlanIDs)
	require.Empty(t, f.template(old.ID).PlanIDs)
}

func TestQualityRuleTemplateRenameMatching(t *testing.T) {
	for _, mode := range []string{"case-insensitive substring", "account ID", "no name filter"} {
		t.Run(mode, func(t *testing.T) {
			f := newQualityTemplateRenameFixture(t)
			account := f.addAccount("A%_1")
			search, newName := f.name("A%_"), "wrapped-"+strings.ToUpper(f.name("A%_2"))
			switch mode {
			case "account ID":
				search, newName = fmt.Sprintf("#%d", account), f.name("B-1")
			case "no name filter":
				search, newName = "", f.name("B-1")
			}
			template := f.createRule(f.rule(search), 1)
			before := f.onlyPlan(account)
			f.rename(account, newName)
			require.Zero(t, f.sync())
			require.Equal(t, before.ID, f.onlyPlan(account).ID)
			require.Equal(t, before.NextRunAt, f.onlyPlan(account).NextRunAt)

			// A successful rematch consumes the pending rename. A later edit of
			// the filter by itself cannot use that rename to remove the plan.
			template.AccountFilter.Search = f.name("no-match")
			_, err := f.repo.Update(f.ctx, template)
			require.NoError(t, err)
			require.Zero(t, f.sync())
			require.Equal(t, before.ID, f.onlyPlan(account).ID)
		})
	}
}
