package repository

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// The ordinary round summary ignores skipped samples. A transferred hold
// instead needs a complete round from the new plan, not a passing subset.
func transferredQualityEvidence(plan *service.ScheduledTestPlan, outcome string) string {
	switch outcome {
	case "passed":
		if plan.QualityRoundIncomplete {
			return "inconclusive"
		}
		if plan.PelicanConfig.Quality.UsesModelResults() && plan.QualityModelOutcomes != nil {
			for _, model := range service.QualityModels(plan) {
				if plan.QualityModelOutcomes[model] != "passed" {
					return "inconclusive"
				}
			}
		}
		return "passed"
	case "failed", "overload":
		return outcome
	default:
		return "inconclusive"
	}
}

// An empty action continues into the existing recovery path. Until then,
// degradation never acquires additional resources under either rule's policy.
func prepareTransferredQualityOutcome(ctx context.Context, tx *sql.Tx, plan *service.ScheduledTestPlan, outcome, status string, state *qualityState) (string, error) {
	q := plan.PelicanConfig.Quality
	canRestore := outcome == "passed" && q.AutoRestore
	if canRestore {
		if status != "active" {
			state.RestoreDiagnostic = qualityRestoreConflict("account_not_active")
			return "restore_conflict", nil
		}
		var expired bool
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(expires_at<=NOW(),false) FROM accounts WHERE id=$1`, plan.AccountID).Scan(&expired); err != nil {
			return "", err
		}
		if expired {
			state.RestoreDiagnostic = qualityRestoreConflict("account_expired")
			return "restore_conflict", nil
		}
	}
	if state.Action == "" && state.RecoveryTarget != nil {
		var rampRaw []byte
		var current int
		if err := tx.QueryRowContext(ctx, `SELECT concurrency,COALESCE(extra->'auto_config_concurrency','{}'::jsonb) FROM accounts WHERE id=$1`, plan.AccountID).Scan(&current, &rampRaw); err != nil {
			return "", err
		}
		var ramp service.AutoConfigConcurrencyState
		if err := json.Unmarshal(rampRaw, &ramp); err != nil {
			return "", err
		}
		owned := !ramp.DegradationHold && ramp.Concurrency == current && ramp.RecoveryTarget > 0 && ramp.RecoveryTarget <= *state.RecoveryTarget
		if owned && current >= ramp.RecoveryTarget {
			if _, err := tx.ExecContext(ctx, `DELETE FROM account_quality_states WHERE plan_id=$1`, plan.ID); err != nil {
				return "", err
			}
			*state = qualityState{}
			if canRestore {
				return "restored", nil
			}
			return "", nil // The ramp is already complete; B can apply a new hold.
		}
		if canRestore {
			if !owned {
				state.RestoreDiagnostic = qualityRestoreConflict("concurrency_changed")
				state.RestoreDiagnostic.CurrentConcurrency = &current
				return "restore_conflict", nil
			}
			return "recovery_started", nil // Keep the existing ramp and its progress.
		}
	}
	if canRestore {
		return "", nil
	}
	if state.Action == service.QualityActionEnableBPS {
		// BPS must still reset its consecutive-pass count on degradation.
		return "", nil
	}
	switch outcome {
	case "failed", "overload":
		return "already_quarantined", nil
	default:
		return outcome, nil
	}
}
