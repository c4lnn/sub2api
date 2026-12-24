package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Lock the account even when the name no longer matches. Reconciliation needs
// the lock through unlinking, and assignment needs it through publishing the link.
func lockQualityTemplateAccountName(ctx context.Context, tx *sql.Tx, accountID int64, search string, lock entsql.LockStrength) (bool, error) {
	d := entsql.Dialect(dialect.Postgres)
	a := d.Table(dbaccount.Table)
	q := d.SelectExpr(entsql.Raw("TRUE")).From(a).
		Where(entsql.EQ(a.C(dbaccount.FieldID), accountID)).
		Where(entsql.IsNull(a.C(dbaccount.FieldDeletedAt))).For(lock)
	if search != "" {
		q.SelectExpr(accountNameOrIDPredicate(q, search))
	}
	query, args := q.Query()
	var matches bool
	err := tx.QueryRowContext(ctx, query, args...).Scan(&matches)
	return matches, err
}

type renamedQualityTemplateLink struct {
	templateID, accountID, planID int64
}

const qualityTemplateWriteLock = "sub2api:quality-rule-template-write"

func lockQualityTemplateWrites(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, qualityTemplateWriteLock)
	return err
}

func (r *qualityRuleTemplateRepository) ReconcileRenamedAccounts(ctx context.Context, templates []*service.QualityRuleTemplate, prepare func(context.Context, *service.QualityRuleTemplate, service.QualityTemplateAccount) (*service.ScheduledTestPlan, error)) (int, error) {
	links, err := r.pendingQualityRenames(ctx)
	if err != nil || len(links) == 0 {
		return 0, err
	}
	byID := make(map[int64]*service.QualityRuleTemplate, len(templates))
	for _, template := range templates {
		byID[template.ID] = template
	}
	created := 0
	var firstErr error
	for _, link := range links {
		if source := byID[link.templateID]; source != nil {
			added, err := r.reconcileRenamedAccount(ctx, link, source, templates, prepare)
			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("reconcile quality template %d plan %d after account rename: %w", link.templateID, link.planID, err)
			}
			if added {
				created++
			}
		}
	}
	return created, firstErr
}

func (r *qualityRuleTemplateRepository) pendingQualityRenames(ctx context.Context) ([]renamedQualityTemplateLink, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT template_id, account_id, plan_id FROM quality_rule_template_accounts
 WHERE name_reconcile_pending AND plan_id IS NOT NULL ORDER BY template_id, account_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var links []renamedQualityTemplateLink
	for rows.Next() {
		var link renamedQualityTemplateLink
		if err := rows.Scan(&link.templateID, &link.accountID, &link.planID); err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	return links, rows.Err()
}

type qualityRenameCandidate struct {
	template *service.QualityRuleTemplate
	account  *dbent.Account
}

type preparedQualityRename struct {
	plan           *service.ScheduledTestPlan
	accountVersion time.Time
}

func (r *qualityRuleTemplateRepository) reconcileRenamedAccount(ctx context.Context, link renamedQualityTemplateLink, source *service.QualityRuleTemplate, templates []*service.QualityRuleTemplate, prepare func(context.Context, *service.QualityRuleTemplate, service.QualityTemplateAccount) (*service.ScheduledTestPlan, error)) (bool, error) {
	var prepared map[int64]preparedQualityRename
	for {
		created, candidate, err := r.tryQualityRename(ctx, link, source, templates, prepared)
		if err != nil || candidate == nil {
			return created, err
		}
		// Model discovery can read upstream. Prepare outside the locks and
		// recheck account eligibility, template versions and the lease before publishing.
		plan, err := prepare(ctx, candidate.template, qualityTemplateAccount(candidate.account))
		if err != nil {
			return false, err
		}
		if prepared == nil {
			prepared = make(map[int64]preparedQualityRename)
		}
		prepared[candidate.template.ID] = preparedQualityRename{plan: plan, accountVersion: candidate.account.UpdatedAt}
	}
}

func (r *qualityRuleTemplateRepository) tryQualityRename(ctx context.Context, link renamedQualityTemplateLink, source *service.QualityRuleTemplate, templates []*service.QualityRuleTemplate, prepared map[int64]preparedQualityRename) (bool, *qualityRenameCandidate, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockQualityTemplateWrites(ctx, tx); err != nil {
		return false, nil, err
	}

	// Lock templates in List order, then the old plan and account. This also
	// fences template edits while selecting the first eligible replacement.
	current, err := lockQualityRenameTemplates(ctx, tx, templates)
	if err != nil || !current {
		return false, nil, err
	}
	oldPlan, err := scanPlan(tx.QueryRowContext(ctx, `SELECT id,account_id,model_id,cron_expression,enabled,max_results,auto_recover,
 last_run_at,next_run_at,created_at,updated_at,pelican_config,running_until
 FROM scheduled_test_plans WHERE id=$1 AND account_id=$2 FOR UPDATE`, link.planID, link.accountID))
	if err != nil {
		return false, nil, ignoreQualityRenameMissingRow(err)
	}
	matches, err := lockQualityTemplateAccountName(ctx, tx, link.accountID, source.AccountFilter.Search, entsql.LockUpdate)
	if err != nil {
		return false, nil, ignoreQualityRenameMissingRow(err)
	}
	var leased bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(p.running_until > clock_timestamp(), FALSE)
 FROM quality_rule_template_accounts l JOIN scheduled_test_plans p ON p.id=l.plan_id
 WHERE l.template_id=$1 AND l.account_id=$2 AND l.plan_id=$3 AND l.name_reconcile_pending`,
		link.templateID, link.accountID, link.planID).Scan(&leased); err != nil {
		return false, nil, ignoreQualityRenameMissingRow(err)
	}
	if matches {
		if _, err := tx.ExecContext(ctx, `UPDATE quality_rule_template_accounts SET name_reconcile_pending=FALSE
 WHERE template_id=$1 AND account_id=$2`, link.templateID, link.accountID); err != nil {
			return false, nil, err
		}
		return false, nil, tx.Commit()
	}
	if leased {
		return false, nil, nil
	}

	driver := entsql.NewDriver(dialect.Postgres, entsql.Conn{ExecQuerier: tx})
	accounts := &accountRepository{client: dbent.NewClient(dbent.Driver(driver))}
	scope := service.QualityRuleScope(oldPlan.PelicanConfig)
	var target *service.QualityRuleTemplate
	var nextPlan *service.ScheduledTestPlan
	for _, template := range templates {
		if !template.Enabled || template.ID == source.ID || service.QualityRuleScope(template.PelicanConfig) != scope {
			continue
		}
		account, err := qualityTemplateAccountsQuery(accounts, template.AccountFilter).Where(dbaccount.IDEQ(link.accountID), func(s *entsql.Selector) {
			links := entsql.Table("quality_rule_template_accounts")
			s.Where(entsql.NotExists(entsql.Select(links.C("account_id")).From(links).Where(entsql.And(
				entsql.EQ(links.C("template_id"), template.ID), entsql.EQ(links.C("account_id"), link.accountID),
			))))
		}).Only(ctx)
		if dbent.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, nil, err
		}
		if !service.QualityTemplateQuotaAvailable(template.AccountFilter, accountEntityToService(account), time.Now()) {
			continue
		}
		config, ok := prepared[template.ID]
		if !ok {
			return false, &qualityRenameCandidate{template: template, account: account}, nil
		}
		if !config.accountVersion.Equal(account.UpdatedAt) {
			return false, nil, nil // Retry discovery on the next sync after an account edit.
		}
		if config.plan != nil {
			target, nextPlan = template, config.plan
			break
		}
	}
	if err := replaceRenamedQualityPlan(ctx, tx, link, oldPlan, target, nextPlan); err != nil {
		return false, nil, err
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	return nextPlan != nil, nil, nil
}

func lockQualityRenameTemplates(ctx context.Context, tx *sql.Tx, templates []*service.QualityRuleTemplate) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, updated_at FROM quality_rule_templates ORDER BY id FOR SHARE`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	i := 0
	for rows.Next() {
		var id int64
		var version time.Time
		if err := rows.Scan(&id, &version); err != nil {
			return false, err
		}
		if i == len(templates) || templates[i].ID != id || !templates[i].UpdatedAt.Equal(version) {
			return false, nil
		}
		i++
	}
	return i == len(templates), rows.Err()
}

func replaceRenamedQualityPlan(ctx context.Context, tx *sql.Tx, link renamedQualityTemplateLink, oldPlan *service.ScheduledTestPlan, target *service.QualityRuleTemplate, next *service.ScheduledTestPlan) error {
	state, err := readQualityState(ctx, tx, oldPlan.ID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM quality_rule_template_accounts WHERE template_id=$1 AND account_id=$2`, link.templateID, link.accountID); err != nil {
		return err
	}
	// The old and new plans occupy the same unique scope. Their replacement,
	// account markers and state are published together on commit.
	if _, err := tx.ExecContext(ctx, `DELETE FROM scheduled_test_plans WHERE id=$1`, oldPlan.ID); err != nil {
		return err
	}
	var created *service.ScheduledTestPlan
	if next != nil {
		if hasTransferableQualityState(&state) {
			firstRetest := oldPlan.NextRunAt
			if state.RetestAfter != nil && (firstRetest == nil || state.RetestAfter.After(*firstRetest)) {
				firstRetest = state.RetestAfter
			}
			if firstRetest != nil {
				next.NextRunAt = firstRetest
			}
		}
		created, err = insertScheduledTestPlan(ctx, tx, next)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO quality_rule_template_accounts(template_id,account_id,plan_id) VALUES($1,$2,$3)`,
			target.ID, link.accountID, created.ID); err != nil {
			return err
		}
	}
	if err := transferQualityTemplateState(ctx, tx, oldPlan, created, &state); err != nil {
		return err
	}
	if created != nil && state.RecoveryConfig != nil {
		return qualityUpsertState(ctx, tx, created.ID, state)
	}
	return nil
}

func ignoreQualityRenameMissingRow(err error) error {
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}
