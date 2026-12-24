package repository

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// The caller holds the plan and account locks, and persists the new plan/state
// (or deletes the old state without replacement) in the same transaction.
func transferQualityTemplateState(ctx context.Context, tx *sql.Tx, oldPlan, newPlan *service.ScheduledTestPlan, state *qualityState) error {
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(extra,'{}'::jsonb) FROM accounts WHERE id=$1`, oldPlan.AccountID).Scan(&raw); err != nil {
		return err
	}
	extra, err := qualityTransferObject(raw)
	if err != nil {
		return err
	}
	changed, err := reassignQualityTemplateState(extra, oldPlan, newPlan, state)
	if err != nil || !changed {
		return err
	}
	updated, err := json.Marshal(extra)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET extra=$2::jsonb,
 updated_at=GREATEST(clock_timestamp(),updated_at+interval '1 microsecond') WHERE id=$1`, oldPlan.AccountID, string(updated)); err != nil {
		return err
	}
	return enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &oldPlan.AccountID, nil, nil)
}

// Only a durable disposition or snapshot carries forward the old recovery
// schedule. Counters, probe guards, and rest metadata do not convey ownership.
func hasTransferableQualityState(state *qualityState) bool {
	return state != nil && (state.Action != "" || hasQualityCooldownOwnership(state) || len(state.Removed) > 0 ||
		len(state.BPSApplied) > 0 || len(state.BPSPrevious) > 0 ||
		hasTransferableQualityState(state.Models) || hasTransferableQualityState(state.Groups))
}

func reassignQualityTemplateState(extra map[string]json.RawMessage, oldPlan, newPlan *service.ScheduledTestPlan, state *qualityState) (bool, error) {
	oldReason := fmt.Sprintf("quality_rule:%d", oldPlan.ID)
	newReason := service.QualityModelManualHoldReason
	if newPlan != nil {
		newReason = fmt.Sprintf("quality_rule:%d", newPlan.ID)
	}
	encodedReason := json.RawMessage(strconv.Quote(newReason))

	changed := false
	for _, key := range [...]string{service.QualityModelIsolationKey, "model_rate_limits"} {
		if len(extra[key]) == 0 {
			continue
		}
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(extra[key], &entries); err != nil {
			return false, fmt.Errorf("decode account %s: %w", key, err)
		}
		rewritten, err := rewriteQualityModelReasons(entries, oldReason, encodedReason)
		if err != nil {
			return false, fmt.Errorf("transfer account %s: %w", key, err)
		}
		if rewritten {
			raw, err := json.Marshal(entries)
			if err != nil {
				return false, err
			}
			extra[key] = raw
			changed = true
		}
	}
	if newPlan == nil {
		*state = qualityState{}
		return changed, nil
	}

	if state.RecoveryConfig == nil && oldPlan.PelicanConfig != nil && hasTransferableQualityState(state) {
		// Clone the stored config, including nested policy slices and pointers.
		raw, err := json.Marshal(oldPlan.PelicanConfig)
		if err != nil {
			return false, err
		}
		var config service.PelicanTestConfig
		if err := json.Unmarshal(raw, &config); err != nil {
			return false, err
		}
		state.RecoveryConfig = &config
	}
	if err := reassignQualityStateSnapshots(state, oldReason, encodedReason); err != nil {
		return false, err
	}
	// The retest guard can force a direct, single-sample run. Only set it when
	// that is already the target plan's configured detection method.
	if cfg := newPlan.PelicanConfig; state.Action == "disable_scheduling" && cfg != nil &&
		cfg.QuestionKind == service.OpenAICodexStateProbeQuestionKind && cfg.TestChannel != "bps" && cfg.ParallelCount <= 1 {
		switch len(cfg.ModelIDs) {
		case 0:
			state.StateProbeModel = newPlan.ModelID
		case 1:
			state.StateProbeModel = cfg.ModelIDs[0]
		}
	}
	return changed, nil
}

func reassignQualityStateSnapshots(state *qualityState, oldReason string, newReason json.RawMessage) error {
	// Rewrite the expected marker independently of the live entry so an
	// administrator's changed fields still conflict at restore time.
	if _, err := rewriteQualityModelReasons(state.ModelApplied, oldReason, newReason); err != nil {
		return fmt.Errorf("transfer model ownership snapshot: %w", err)
	}
	state.FailureStreak, state.PassStreak, state.Quality5xxEpisode = 0, 0, 0
	state.StateProbeModel = ""
	if state.Models != nil {
		if err := reassignQualityStateSnapshots(state.Models, oldReason, newReason); err != nil {
			return err
		}
	}
	if state.Groups != nil {
		return reassignQualityStateSnapshots(state.Groups, oldReason, newReason)
	}
	return nil
}

// Non-objects are not known marker layouts. Keep them as-is; invalid JSON
// remains an error rather than being mistaken for a missing marker.
func qualityTransferObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		if !json.Valid(raw) {
			return nil, fmt.Errorf("invalid quality marker JSON")
		}
		return nil, nil
	}
	var object map[string]json.RawMessage
	err := json.Unmarshal(raw, &object)
	return object, err
}

func rewriteQualityModelReasons(entries map[string]json.RawMessage, oldReason string, newReason json.RawMessage) (bool, error) {
	changed := false
	for model, raw := range entries {
		entry, err := qualityTransferObject(raw)
		if err != nil {
			return false, fmt.Errorf("decode model %q: %w", model, err)
		}
		value := entry["reason"]
		if len(value) == 0 || value[0] != '"' {
			continue
		}
		var reason string
		if err := json.Unmarshal(value, &reason); err != nil {
			return false, err
		}
		if reason != oldReason {
			continue
		}
		entry["reason"] = newReason
		rewritten, err := json.Marshal(entry)
		if err != nil {
			return false, err
		}
		entries[model] = rewritten
		changed = true
	}
	return changed, nil
}
