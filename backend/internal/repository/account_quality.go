package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

func (r *scheduledTestPlanRepository) ListQualityPlans(ctx context.Context) ([]*service.ScheduledTestPlan, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT p.id, p.account_id, p.model_id, p.cron_expression, p.enabled, p.max_results, p.auto_recover, p.last_run_at, p.next_run_at, p.created_at, p.updated_at, p.pelican_config, p.running_until, a.name
 FROM scheduled_test_plans p JOIN accounts a ON a.id=p.account_id
 WHERE p.pelican_config->'quality' IS NOT NULL AND a.deleted_at IS NULL ORDER BY p.id DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanPlans(rows, true)
}
func (r *scheduledTestPlanRepository) TriggerQuality(ctx context.Context, id int64) error {
	result, err := r.db.ExecContext(ctx, `UPDATE scheduled_test_plans SET next_run_at=NOW(), updated_at=NOW(),
 pelican_config=pelican_config || jsonb_build_object('_manual_quality_run',true,'_manual_quality_run_id',gen_random_uuid()::text)
 WHERE id=$1 AND enabled AND pelican_config->'quality' IS NOT NULL AND (running_until IS NULL OR running_until<NOW())
 AND NOT EXISTS (SELECT 1 FROM account_quality_states rest WHERE rest.plan_id=scheduled_test_plans.id
 AND (((rest.state ? 'recovery_config' OR rest.state->>'retest_reason'='overload'
 OR COALESCE((pelican_config->'quality'->>'retest_rest_minutes')::int,0)>0)
 AND (rest.state->>'retest_after')::timestamptz>NOW())
 OR (rest.state ? 'recovery_config' AND last_run_at IS NULL AND next_run_at>NOW())))`, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("plan must be enabled, idle and outside its quality retest rest period")
	}
	return nil
}

type qualityGroup struct {
	AccountID     int64           `json:"account_id"`
	GroupID       int64           `json:"group_id"`
	Priority      int             `json:"priority"`
	CreatedAt     time.Time       `json:"created_at"`
	AllowedModels json.RawMessage `json:"allowed_models"`
}
type qualityState struct {
	RetestAfter     *time.Time `json:"retest_after,omitempty"`
	RetestReason    string     `json:"retest_reason,omitempty"`
	StateProbeModel string     `json:"state_probe_model,omitempty"`
	// A renamed account's new rule collects evidence for the original action.
	RecoveryConfig *service.PelicanTestConfig `json:"recovery_config,omitempty"`
	// Transaction-local evidence, copied to the result even when restore rolls
	// back. Never persist diagnostics as ownership or use them as a restore guard.
	RestoreDiagnostic *service.QualityRestoreDiagnostic `json:"-"`
	// Composite policies compose the same model/group transitions used by the
	// standalone actions. Persistent entries never share native cooldown storage.
	PersistentModels  bool            `json:"persistent_models,omitempty"`
	Models            *qualityState   `json:"models,omitempty"`
	Groups            *qualityState   `json:"groups,omitempty"`
	IsolationModels   []string        `json:"isolation_models,omitempty"`
	IsolationGroupIDs []int64         `json:"isolation_group_ids,omitempty"`
	Quality5xxEpisode int64           `json:"quality_5xx_episode,omitempty"`
	Action            string          `json:"action"`
	AccountVersion    time.Time       `json:"account_version"`
	Removed           []qualityGroup  `json:"removed"`
	Remaining         json.RawMessage `json:"remaining"`
	// FailureStreak 由多轮失败确认和「降智开 BPS」共用。
	FailureStreak int `json:"failure_streak,omitempty"`
	// 以下仅用于「降智开 BPS」的恢复确认和 Extra 快照。
	PassStreak  int                        `json:"pass_streak,omitempty"`
	BPSPrevious map[string]json.RawMessage `json:"bps_previous,omitempty"`
	BPSApplied  map[string]json.RawMessage `json:"bps_applied,omitempty"`
	// ModelRateLimits stores the pre-existing native cooldown entry for each
	// model key so a quality rule can restore it without clearing unrelated
	// cooldowns.
	ModelRateLimits     map[string]json.RawMessage `json:"model_rate_limits,omitempty"`
	ModelApplied        map[string]json.RawMessage `json:"model_applied,omitempty"`
	PreviousConcurrency *int                       `json:"previous_concurrency,omitempty"`
	AppliedConcurrency  *int                       `json:"applied_concurrency,omitempty"`
	RecoveryConcurrency int                        `json:"recovery_concurrency,omitempty"`
	RecoveryTarget      *int                       `json:"recovery_target,omitempty"`
	NativeRecovery      bool                       `json:"native_recovery,omitempty"`
}

// Lease/version checks, account mutation, ownership and scheduler invalidation
// commit together. A paused, edited, deleted or expired run cannot change accounts.
func (r *scheduledTestPlanRepository) ApplyQualityOutcome(ctx context.Context, plan *service.ScheduledTestPlan, until time.Time, outcome string) (string, error) {
	plan.QualityRestoreDiagnostic = nil
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	commit := false
	action, err := applyQualityOutcomeTx(ctx, tx, plan, until, outcome, &commit)
	if err != nil || !commit {
		return action, err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return action, nil
}

// HasQualityState reports whether the plan currently owns an account
// mutation (a non-empty quality action state). The strict quality patrol
// sync uses it to keep plans whose removal is still awaiting auto-restore.
func (r *scheduledTestPlanRepository) HasQualityState(ctx context.Context, planID int64) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_quality_states WHERE plan_id=$1 AND COALESCE(state->>'action','')<>'')`, planID).Scan(&exists)
	return exists, err
}

func qualityActionRollsBack(action string) bool {
	switch action {
	case "action_conflict", "restore_conflict", "stale_run", "account_deleted":
		return true
	}
	return false
}

// Caller commits only complete actions; rejected partial transitions roll back.
func applyQualityOutcomeTx(ctx context.Context, tx *sql.Tx, plan *service.ScheduledTestPlan, until time.Time, outcome string, commit *bool) (string, error) {
	action, err := applyQualityOutcomeWithoutRestTx(ctx, tx, plan, until, outcome, commit)
	if err != nil || !*commit || qualityActionRollsBack(action) || plan.PelicanConfig == nil || plan.PelicanConfig.Quality == nil {
		return action, err
	}
	q := plan.PelicanConfig.Quality
	if plan.PelicanConfig.QuestionKind == service.QualityRandomQuestionKind && !plan.QualityBatchEvaluated {
		return action, nil
	}
	failed := outcome == "failed"
	if q.UsesModelResults() && len(plan.QualityModelOutcomes) > 0 {
		failed = false
		for _, modelOutcome := range plan.QualityModelOutcomes {
			failed = failed || modelOutcome == "failed"
		}
	}
	minutes, reason := q.RetestRestMinutes, "degraded"
	firstOverload := outcome == "overload" && action == "scheduling_disabled"
	if firstOverload || (outcome == "overload" && action == "already_quarantined") {
		minutes, reason = q.OverloadRetestIntervalMinutes(), "overload"
	} else if !failed || !q.UsesRetestRest() || minutes <= 0 {
		return action, nil
	}
	if minutes == 0 {
		_, err = tx.ExecContext(ctx, `UPDATE account_quality_states SET state=state - 'retest_reason' - 'retest_after'
 WHERE plan_id=$1 AND state->>'retest_reason'='overload'`, plan.ID)
	} else {
		// The first overload schedules a probe at its deadline. Subsequent overloads
		// extend the recorded schedule just like confirmed degradation.
		_, err = tx.ExecContext(ctx, `WITH resting AS (
 UPDATE account_quality_states SET state=state || jsonb_build_object(
 'retest_reason',$3::text,'retest_after',clock_timestamp()+make_interval(mins => $2::int))
 WHERE plan_id=$1 AND state->>'action' IN ('remove_groups','disable_scheduling','remove_models','isolate_models')
 RETURNING (state->>'retest_after')::timestamptz AS deadline
 ) UPDATE scheduled_test_plans SET next_run_at=CASE WHEN $4 THEN resting.deadline
 ELSE GREATEST(next_run_at,resting.deadline) END FROM resting WHERE id=$1`, plan.ID, minutes, reason, firstOverload)
	}
	if err != nil {
		*commit = false
	}
	return action, err
}

func applyQualityOutcomeWithoutRestTx(ctx context.Context, tx *sql.Tx, plan *service.ScheduledTestPlan, until time.Time, outcome string, commit *bool) (string, error) {
	plan.QualityRestoreDiagnostic = nil
	var valid bool
	var err error
	err = tx.QueryRowContext(ctx, `SELECT enabled AND updated_at=$2 AND running_until IS NOT NULL AND running_until=$3 AND running_until>clock_timestamp()
 FROM scheduled_test_plans WHERE id=$1 FOR UPDATE`, plan.ID, plan.UpdatedAt, until).Scan(&valid)
	if err == sql.ErrNoRows || (err == nil && !valid) {
		return "stale_run", nil
	}
	if err != nil {
		return "", err
	}
	// A stale run needs only its lease/version, not an execution config. Keep
	// that guard before reading optional snapshots or touching account state.
	if plan.PelicanConfig == nil || plan.PelicanConfig.Quality == nil {
		return "inconclusive", nil
	}
	if plan.PelicanConfig.QuestionKind == service.QualityRandomQuestionKind && !plan.QualityBatchEvaluated && outcome != "pending" {
		outcome = "inconclusive"
		plan.QualityModelOutcomes = nil
	}

	if plan.PelicanConfig.Quality.Action == service.QualityActionOpenAITwoFAAdmission {
		action, applyErr := applyOpenAITwoFAAdmissionOutcome(ctx, tx, plan, until, outcome)
		if applyErr != nil {
			return "", applyErr
		}
		*commit = true
		return action, nil
	}

	q := plan.PelicanConfig.Quality
	directProbe := plan.PelicanConfig.QuestionKind == service.OpenAICodexStateProbeQuestionKind &&
		plan.PelicanConfig.TestChannel != "bps" && !plan.PelicanConfig.BPSRecoveryPending
	if outcome == "overload" && (!directProbe || q.Action != "disable_scheduling") {
		return "inconclusive", nil
	}
	// Manual switching relinquishes ownership under the account lock. Read the
	// state after taking that lock so a waiting restore sees the manual decision.
	var version time.Time
	var schedulable bool
	var status string
	if q.Action != service.QualityActionObserveOnly {
		err = tx.QueryRowContext(ctx, `SELECT updated_at, schedulable, status FROM accounts WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, plan.AccountID).Scan(&version, &schedulable, &status)
		if err == sql.ErrNoRows {
			return "account_deleted", nil
		}
		if err != nil {
			return "", err
		}
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT state FROM account_quality_states WHERE plan_id=$1`, plan.ID).Scan(&raw)
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	var state qualityState
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &state); err != nil {
			return "", err
		}
	}

	if state.RecoveryConfig == nil {
		if err = checkQualityIsolationScope(plan, &state); err != nil {
			return "action_conflict", nil
		}
	}

	if q.Action == service.QualityActionObserveOnly && state.RecoveryConfig != nil {
		*commit = true
		return "observed", nil
	}
	if plan.PelicanConfig.Quality.Action == service.QualityActionObserveOnly && state.Action != service.QualityActionIsolateModels {
		// Relinquish any former action without restoring or changing account
		// settings; observation leaves BPS lifecycle to independent policies.
		if _, err = tx.ExecContext(ctx, `DELETE FROM account_quality_states WHERE plan_id=$1`, plan.ID); err != nil {
			return "", err
		}
		*commit = true
		return "observed", nil
	}
	// A persisted model-cooldown episode fences even a completed probe.
	if state.Quality5xxEpisode != plan.Quality5xxEpisode {
		return "stale_run", nil
	}
	if plan.QualityBatchEvaluated && len(plan.QualityBatchModels) > 0 {
		var mapping []byte
		account := &service.Account{}
		if err = tx.QueryRowContext(ctx, `SELECT platform,COALESCE(credentials->'model_mapping','{}'::jsonb) FROM accounts WHERE id=$1`, plan.AccountID).Scan(&account.Platform, &mapping); err != nil {
			return "", err
		}
		var models map[string]any
		if err = json.Unmarshal(mapping, &models); err != nil {
			return "", err
		}
		account.Credentials = map[string]any{"model_mapping": models}
		for model, mapped := range plan.QualityBatchModels {
			if mapped == "" || account.GetMappedModel(model) != mapped {
				return "stale_run", nil
			}
		}
	}
	defer func() {
		diagnostic := plan.QualityRestoreDiagnostic
		if diagnostic == nil {
			diagnostic = state.RestoreDiagnostic
		}
		if diagnostic == nil {
			return
		}
		diagnostic.Scope = state.Action
		diagnostic.AccountStatus = status
		diagnostic.Schedulable = &schedulable
		diagnostic.AccountVersion = &version
		if !state.AccountVersion.IsZero() {
			diagnostic.OwnedAccountVersion = &state.AccountVersion
		}
		plan.QualityRestoreDiagnostic = diagnostic
	}()
	if state.RecoveryConfig != nil {
		outcome = transferredQualityEvidence(plan, outcome)
		action, transferErr := prepareTransferredQualityOutcome(ctx, tx, plan, outcome, status, &state)
		if transferErr != nil || action != "" {
			*commit = transferErr == nil && !qualityActionRollsBack(action)
			return action, transferErr
		}
	}
	if outcome == "overload" && state.Action != "" && state.Action != "disable_scheduling" {
		return "action_conflict", nil
	}
	restoringSchedule := state.Action == "disable_scheduling" && outcome == "passed" && q.AutoRestore
	if restoringSchedule && state.RecoveryConfig == nil && state.StateProbeModel != "" && (!directProbe || plan.ModelID != state.StateProbeModel) {
		return "inconclusive", nil
	}
	// A different owner in this scope prevents both acquisition and recovery.
	if state.Action == "" || restoringSchedule {
		var owned bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM account_quality_states s JOIN scheduled_test_plans p ON p.id=s.plan_id
 WHERE p.account_id=$1 AND p.id<>$2 AND COALESCE(s.state->>'action','')<>''
 AND (s.state->>'action'='enable_bps')=$3)`, plan.AccountID, plan.ID, !restoringSchedule && q.Action == service.QualityActionEnableBPS).Scan(&owned)
		if err != nil {
			return "", err
		}
		if owned {
			return "action_conflict", nil
		}
	}
	if state.Action == service.QualityActionIsolateModels || (state.Action == "" && plan.PelicanConfig.Quality.Action == service.QualityActionIsolateModels) {
		action, applyErr := applyQualityIsolation(ctx, tx, plan, status, &state)
		if applyErr != nil {
			return "", applyErr
		}
		if action == "action_conflict" || action == "restore_conflict" {
			return action, nil
		}
		*commit = true
		return action, nil
	}
	// 已被本规则开过 BPS 的账号即便规则后来改了动作，也由 BPS 分支负责恢复。
	if state.Action == service.QualityActionRemoveModel || (state.Action == "" && q.Action == service.QualityActionRemoveModel) {
		if state.RecoveryConfig == nil {
			if state.RecoveryConcurrency <= 0 {
				state.RecoveryConcurrency = q.RecoveryConcurrency
			}
			state.NativeRecovery = q.TriggerOnUpstream5xx
		}
		action, err := applyQualityModelOutcome(ctx, tx, plan, outcome, status, state)
		if err != nil {
			return "", err
		}
		*commit = state.RecoveryConfig == nil || !qualityActionRollsBack(action)
		return action, nil
	}
	if state.Action == service.QualityActionEnableBPS || (state.Action == "" && q.Action == service.QualityActionEnableBPS) {
		action, err := applyQualityBPSOutcome(ctx, tx, plan, outcome, status, state, len(raw) > 0)
		if err != nil {
			return "", err
		}
		*commit = state.RecoveryConfig == nil || !qualityActionRollsBack(action)
		return action, nil
	}
	if state.Action == "" && state.FailureStreak > 0 && !q.UsesFailureConfirmation() {
		// 当前规则无需多轮确认，清除旧的失败计数。
		if _, err = tx.ExecContext(ctx, `DELETE FROM account_quality_states WHERE plan_id=$1`, plan.ID); err != nil {
			return "", err
		}
		state = qualityState{}
	}
	groups, err := qualityGroups(ctx, tx, plan.AccountID)
	if err != nil {
		return "", err
	}
	action := "no_change"
	changed := false
	switch {
	case outcome == "inconclusive":
		action = "inconclusive"
	case (outcome == "failed" || outcome == "overload") && state.Action != "":
		action = "already_quarantined"
		clearOverloadRest := outcome == "failed" && state.RetestReason == "overload" && q.RetestRestMinutes == 0
		// A 5xx probe can confirm overload on a hold originally acquired by an answer test.
		recordProbe := outcome == "overload" && state.StateProbeModel == ""
		if clearOverloadRest || recordProbe {
			if clearOverloadRest {
				state.RetestReason, state.RetestAfter = "", nil
			} else {
				state.StateProbeModel = plan.ModelID
			}
			if err = qualityUpsertState(ctx, tx, plan.ID, state); err != nil {
				return "", err
			}
		}
	case outcome == "failed" && q.UsesFailureConfirmation() && state.FailureStreak+1 < q.ConfirmRounds:
		state.FailureStreak++
		if err = qualityUpsertState(ctx, tx, plan.ID, state); err != nil {
			return "", err
		}
		action = fmt.Sprintf("failure_counted:%d/%d", state.FailureStreak, q.ConfirmRounds)
	case outcome == "failed" || outcome == "overload":
		state.FailureStreak = 0
		state.Action = q.Action
		switch q.Action {
		case "disable_scheduling":
			if schedulable {
				if directProbe {
					state.StateProbeModel = plan.ModelID
				}
				_, err = tx.ExecContext(ctx, `UPDATE accounts SET schedulable=false, updated_at=clock_timestamp() WHERE id=$1`, plan.AccountID)
				changed = true
				action = "scheduling_disabled"
			}
		case "remove_groups":
			err = removeQualityGroups(ctx, tx, plan.AccountID, q.RemoveGroupIDs, &state)
			changed = len(state.Removed) > 0
			if changed {
				action = "groups_removed"
			}
		}
		if err != nil {
			return "", err
		}
		if changed {
			if err = tx.QueryRowContext(ctx, `SELECT updated_at FROM accounts WHERE id=$1`, plan.AccountID).Scan(&state.AccountVersion); err != nil {
				return "", err
			}
			state.Remaining, err = qualityGroups(ctx, tx, plan.AccountID)
			if err != nil {
				return "", err
			}
			if err = qualityUpsertState(ctx, tx, plan.ID, state); err != nil {
				return "", err
			}
		} else if q.UsesFailureConfirmation() {
			// The confirmed failure changed nothing (e.g. the account was
			// already out of the target groups); drop the counting state.
			if _, err = tx.ExecContext(ctx, `DELETE FROM account_quality_states WHERE plan_id=$1`, plan.ID); err != nil {
				return "", err
			}
		}
	case outcome == "passed" && state.Action != "" && q.AutoRestore:
		// Restore only the mutation owned by this quality rule. Other account or
		// membership edits must not turn an enabled auto-restore rule into a
		// manual cleanup task. A non-active account is not safe to reactivate.
		if status != "active" {
			state.RestoreDiagnostic = qualityRestoreConflict("account_not_active")
			return "restore_conflict", nil
		}
		switch state.Action {
		case "disable_scheduling":
			_, err = tx.ExecContext(ctx, `UPDATE accounts SET schedulable=true, updated_at=clock_timestamp() WHERE id=$1 AND (expires_at IS NULL OR expires_at>NOW())`, plan.AccountID)
			if err == nil {
				var enabled bool
				err = tx.QueryRowContext(ctx, `SELECT schedulable FROM accounts WHERE id=$1`, plan.AccountID).Scan(&enabled)
				if err == nil && !enabled {
					state.RestoreDiagnostic = qualityRestoreConflict("account_expired")
					return "restore_conflict", nil
				}
			}
		case "remove_groups":
			var conflict bool
			conflict, err = restoreQualityGroups(ctx, tx, plan.AccountID, &state)
			if conflict {
				return "restore_conflict", nil
			}
		}
		if err != nil {
			return "", err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM account_quality_states WHERE plan_id=$1`, plan.ID); err != nil {
			return "", err
		}
		changed = true
		action = "restored"
	case outcome == "passed" && state.Action == "" && state.FailureStreak > 0:
		// A passed round resets a pending failure-confirmation streak.
		if _, err = tx.ExecContext(ctx, `DELETE FROM account_quality_states WHERE plan_id=$1`, plan.ID); err != nil {
			return "", err
		}
		action = "passed"
	case outcome == "passed":
		action = "passed"
	}
	if changed {
		if err = qualityGroupsChanged(ctx, tx, plan.AccountID, groups, state.Removed); err != nil {
			return "", err
		}
	}

	*commit = true
	return action, nil
}
func qualityGroups(ctx context.Context, tx *sql.Tx, accountID int64) ([]byte, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(g) ORDER BY g.group_id),'[]'::jsonb) FROM account_groups g WHERE account_id=$1`, accountID).Scan(&raw)
	return raw, err
}

// Global operation history is cursor-paginated independently of account/rule selection.
// Response bodies are loaded through the existing per-result detail endpoint.

func (r *scheduledTestResultRepository) ListQualityHistory(ctx context.Context, beforeID int64, limit int) ([]*service.QualityHistoryResult, error) {
	rows, err := r.db.QueryContext(ctx, `WITH rounds AS (
 SELECT r.*, a.id AS account_id,a.name AS account_name,
 row_number() OVER round_window AS row_in_round,
 max(CASE r.pelican_config->>'quality_429_streak' WHEN '3' THEN 3 WHEN '2' THEN 2 WHEN '1' THEN 1 ELSE 0 END) OVER round_window AS rate_limit_streak,
 count(*) FILTER (WHERE r.status='success') OVER round_window AS passed_count,
 count(*) FILTER (WHERE r.status='skipped') OVER round_window AS skipped_count,
 GREATEST(count(*) OVER round_window,COALESCE((r.pelican_config->>'parallel_count')::int,0)) AS total_count,
 array_agg(r.id) OVER round_window AS result_ids,
 min(r.started_at) OVER round_window AS round_started_at,
 max(r.finished_at) OVER round_window AS round_finished_at,
 bool_and(r.status='success') OVER round_window AS all_passed,
 bool_or(r.error_message='answer_mismatch') OVER round_window AS any_wrong
 FROM scheduled_test_results r JOIN scheduled_test_plans p ON p.id=r.plan_id JOIN accounts a ON a.id=p.account_id
 WHERE r.pelican_config->'quality' IS NOT NULL AND a.deleted_at IS NULL
 WINDOW round_window AS (PARTITION BY r.plan_id,COALESCE(NULLIF(r.quality_round_id,''),r.id::text) ORDER BY r.id DESC ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
 ) SELECT id,plan_id,CASE WHEN all_passed THEN 'success' ELSE 'failed' END,
 CASE WHEN any_wrong THEN 'answer_mismatch' ELSE error_message END,
 latency_ms,round_started_at,round_finished_at,created_at,pelican_config,quality_action,quality_judgment,account_id,account_name,passed_count,total_count,skipped_count,result_ids,rate_limit_streak
 FROM rounds WHERE row_in_round=1 AND ($1::bigint=0 OR id<$1) ORDER BY id DESC LIMIT $2`, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]*service.QualityHistoryResult, 0)
	for rows.Next() {
		item := &service.QualityHistoryResult{}
		var cfg, judgment []byte
		if err := rows.Scan(&item.ID, &item.PlanID, &item.Status, &item.ErrorMessage, &item.LatencyMs, &item.StartedAt, &item.FinishedAt, &item.CreatedAt, &cfg, &item.QualityAction, &judgment, &item.AccountID, &item.AccountName, &item.PassedCount, &item.TotalCount, &item.SkippedCount, pq.Array(&item.ResultIDs), &item.Quality429Streak); err != nil {
			return nil, err
		}
		if len(cfg) > 0 {
			if err := json.Unmarshal(cfg, &item.PelicanConfig); err != nil {
				return nil, err
			}
		}
		if len(judgment) > 0 {
			if err := json.Unmarshal(judgment, &item.QualityJudgment); err != nil {
				return nil, err
			}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
