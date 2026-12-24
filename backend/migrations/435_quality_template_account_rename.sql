ALTER TABLE quality_rule_template_accounts
    ADD COLUMN name_reconcile_pending BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX idx_quality_rule_template_accounts_live_account
    ON quality_rule_template_accounts (account_id) WHERE plan_id IS NOT NULL;
CREATE INDEX idx_quality_rule_template_accounts_name_pending
    ON quality_rule_template_accounts (template_id, account_id)
    WHERE name_reconcile_pending AND plan_id IS NOT NULL;

CREATE FUNCTION mark_quality_template_account_rename() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    UPDATE quality_rule_template_accounts AS link
    SET name_reconcile_pending = TRUE
    FROM quality_rule_templates AS template
    WHERE link.account_id = NEW.id
      AND link.template_id = template.id
      AND link.plan_id IS NOT NULL
      AND NOT link.name_reconcile_pending
      AND COALESCE(template.account_filter->>'search', '') <> '';
    RETURN NEW;
END;
$$;

CREATE TRIGGER quality_template_account_rename
    AFTER UPDATE OF name ON accounts
    FOR EACH ROW WHEN (OLD.name IS DISTINCT FROM NEW.name)
    EXECUTE FUNCTION mark_quality_template_account_rename();
