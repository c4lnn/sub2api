package repository

import (
	"context"
	"database/sql"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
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

func (r *qualityRuleTemplateRepository) ReconcileRenamedAccounts(ctx context.Context) error {
	rows, err := r.db.QueryContext(ctx, `SELECT template_id, account_id, plan_id FROM quality_rule_template_accounts
 WHERE name_reconcile_pending AND plan_id IS NOT NULL ORDER BY template_id, account_id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var links []renamedQualityTemplateLink
	for rows.Next() {
		var link renamedQualityTemplateLink
		if err := rows.Scan(&link.templateID, &link.accountID, &link.planID); err != nil {
			return err
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	var firstErr error
	for _, link := range links {
		if err := r.reconcileRenamedAccount(ctx, link); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("reconcile quality template %d plan %d after account rename: %w", link.templateID, link.planID, err)
		}
	}
	return firstErr
}

func (r *qualityRuleTemplateRepository) reconcileRenamedAccount(ctx context.Context, link renamedQualityTemplateLink) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Match template edits and outcome application: template, plan, account.
	// Account renames also lock account before touching the link.
	var search string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(account_filter->>'search','') FROM quality_rule_templates
 WHERE id=$1 FOR SHARE`, link.templateID).Scan(&search); err != nil {
		return ignoreQualityRenameMissingRow(err)
	}
	var planID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM scheduled_test_plans WHERE id=$1 AND account_id=$2 FOR UPDATE`,
		link.planID, link.accountID).Scan(&planID); err != nil {
		return ignoreQualityRenameMissingRow(err)
	}
	matches, err := lockQualityTemplateAccountName(ctx, tx, link.accountID, search, entsql.LockUpdate)
	if err != nil {
		return ignoreQualityRenameMissingRow(err)
	}

	var leased bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(p.running_until > clock_timestamp(), FALSE)
 FROM quality_rule_template_accounts l JOIN scheduled_test_plans p ON p.id=l.plan_id
 WHERE l.template_id=$1 AND l.account_id=$2 AND l.plan_id=$3 AND l.name_reconcile_pending`,
		link.templateID, link.accountID, link.planID).Scan(&leased); err != nil {
		return ignoreQualityRenameMissingRow(err)
	}
	if matches {
		if _, err := tx.ExecContext(ctx, `UPDATE quality_rule_template_accounts SET name_reconcile_pending=FALSE
 WHERE template_id=$1 AND account_id=$2`, link.templateID, link.accountID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if leased {
		return nil
	}
	if err := deleteScheduledTestPlanTx(ctx, tx, link.planID, true); err != nil {
		if infraerrors.Reason(err) == service.QualityScopeConflictReason {
			return nil
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM quality_rule_template_accounts WHERE template_id=$1 AND account_id=$2`,
		link.templateID, link.accountID); err != nil {
		return err
	}
	return tx.Commit()
}

func ignoreQualityRenameMissingRow(err error) error {
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}
