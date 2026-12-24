package repository

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestReassignQualityTemplateStateTransfersNestedModelReasons(t *testing.T) {
	extra := map[string]json.RawMessage{
		service.QualityModelIsolationKey: json.RawMessage(`{
			"sol":{"reason":"quality_rule:12","isolated_at":"manual-edit","allowed_models":["other"]},
			"astra":{"reason":"manual","isolated_at":"unchanged"},
			"opaque":[1,2]
		}`),
		"model_rate_limits": json.RawMessage(`{
			"luna":{"reason":"quality_rule:12","rate_limit_reset_at":"2026-01-01T00:00:00Z","limit":9007199254740993},
			"terra":{"reason":"quality_rule:90","rate_limit_reset_at":"2026-01-02T00:00:00Z"},
			"nano":{"reason":"upstream_429","rate_limit_reset_at":"2026-01-03T00:00:00Z"}
		}`),
		"auto_config_concurrency": json.RawMessage(`{"recovery_target":5}`),
	}
	state := qualityState{
		Action: service.QualityActionIsolateModels,
		Models: &qualityState{
			ModelApplied: map[string]json.RawMessage{
				"sol":   json.RawMessage(`{"reason":"quality_rule:12","isolated_at":"original"}`),
				"astra": json.RawMessage(`{"reason":"quality_rule:12","isolated_at":"different-owner"}`),
			},
		},
		Groups: &qualityState{
			Models: &qualityState{
				ModelApplied: map[string]json.RawMessage{
					"luna":  json.RawMessage(`{"reason":"quality_rule:12","rate_limit_reset_at":"2026-01-01T00:00:00Z","limit":9007199254740993}`),
					"terra": json.RawMessage(`{"reason":"quality_rule:90"}`),
				},
				ModelRateLimits: map[string]json.RawMessage{"luna": json.RawMessage(`{"reason":"upstream_429"}`)},
			},
		},
	}
	old := &service.ScheduledTestPlan{ID: 12}
	next := &service.ScheduledTestPlan{ID: 13}
	changed, err := reassignQualityTemplateState(extra, old, next, &state)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{
		"sol":{"reason":"quality_rule:13","isolated_at":"manual-edit","allowed_models":["other"]},
		"astra":{"reason":"manual","isolated_at":"unchanged"},
		"opaque":[1,2]
	}`, string(extra[service.QualityModelIsolationKey]))
	require.JSONEq(t, `{
		"luna":{"reason":"quality_rule:13","rate_limit_reset_at":"2026-01-01T00:00:00Z","limit":9007199254740993},
		"terra":{"reason":"quality_rule:90","rate_limit_reset_at":"2026-01-02T00:00:00Z"},
		"nano":{"reason":"upstream_429","rate_limit_reset_at":"2026-01-03T00:00:00Z"}
	}`, string(extra["model_rate_limits"]))
	require.Contains(t, string(extra["model_rate_limits"]), `9007199254740993`)
	require.Equal(t, `{"recovery_target":5}`, string(extra["auto_config_concurrency"]))
	var liveIsolation, liveCooldowns map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(extra[service.QualityModelIsolationKey], &liveIsolation))
	require.NoError(t, json.Unmarshal(extra["model_rate_limits"], &liveCooldowns))
	require.Equal(t, "changed_same_owner", modelOwnershipEntry("sol", state.Models.ModelApplied["sol"], liveIsolation["sol"], next.ID).Status)
	require.Equal(t, "external_owner", modelOwnershipEntry("astra", state.Models.ModelApplied["astra"], liveIsolation["astra"], next.ID).Status)
	require.Equal(t, "managed", modelOwnershipEntry("luna", state.Groups.Models.ModelApplied["luna"], liveCooldowns["luna"], next.ID).Status)
	require.JSONEq(t, `{"reason":"quality_rule:90"}`, string(state.Groups.Models.ModelApplied["terra"]))
	require.JSONEq(t, `{"reason":"upstream_429"}`, string(state.Groups.Models.ModelRateLimits["luna"]))
}

func TestReassignQualityTemplateStateDetachesToPersistentManualHolds(t *testing.T) {
	iso := service.QualityModelIsolationKey
	extra := map[string]json.RawMessage{
		iso:                 json.RawMessage(`{"sol":{"reason":"quality_rule:12","isolated_at":"stamp","extra_field":true}}`),
		"model_rate_limits": json.RawMessage(`{"luna":{"reason":"quality_rule:12","rate_limit_reset_at":"2000-01-01T00:00:00Z"}}`),
	}
	state := qualityState{Action: service.QualityActionIsolateModels}
	changed, err := reassignQualityTemplateState(extra, &service.ScheduledTestPlan{ID: 12}, nil, &state)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, qualityState{}, state)
	require.JSONEq(t, `{"sol":{"reason":"`+service.QualityModelManualHoldReason+`","isolated_at":"stamp","extra_field":true}}`, string(extra[iso]))
	require.JSONEq(t, `{"luna":{"reason":"`+service.QualityModelManualHoldReason+`","rate_limit_reset_at":"2000-01-01T00:00:00Z"}}`, string(extra["model_rate_limits"]))
	account := &service.Account{Platform: service.PlatformOpenAI, Status: "active", Schedulable: true, Extra: map[string]any{}}
	for _, field := range []string{iso, "model_rate_limits"} {
		var entries map[string]any
		require.NoError(t, json.Unmarshal(extra[field], &entries))
		account.Extra[field] = entries
		for _, entry := range entries {
			raw, err := json.Marshal(entry)
			require.NoError(t, err)
			owner, id := qualityEntryOwner(raw, 12)
			require.Equal(t, "external", owner)
			require.Zero(t, id)
		}
	}
	require.False(t, account.IsSchedulableForModel("sol"))
	require.False(t, account.IsSchedulableForModel("luna"))
	require.True(t, account.IsSchedulableForModel("terra"))
}

func TestReassignQualityTemplateStatePreservesRecoveryAndRestButResetsCounters(t *testing.T) {
	old := &service.ScheduledTestPlan{ID: 12, PelicanConfig: &service.PelicanTestConfig{
		ModelIDs: []string{"old-model"}, Quality: &service.QualityPolicy{Action: "disable_scheduling", RemoveGroupIDs: []int64{42}},
	}}
	next := &service.ScheduledTestPlan{ID: 13, ModelID: "new-model", PelicanConfig: &service.PelicanTestConfig{QuestionKind: service.OpenAICodexStateProbeQuestionKind}}
	end := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	before, applied, target := 20, 4, 12
	state := qualityState{
		Action: "disable_scheduling", StateProbeModel: "old-model", RetestAfter: &end, RetestReason: "overload",
		FailureStreak: 3, PassStreak: 2, Quality5xxEpisode: 1,
		PreviousConcurrency: &before, AppliedConcurrency: &applied, RecoveryTarget: &target,
		BPSPrevious: map[string]json.RawMessage{"enabled": json.RawMessage(`false`)},
		BPSApplied:  map[string]json.RawMessage{"enabled": json.RawMessage(`true`)},
		Removed:     []qualityGroup{{GroupID: 42, Priority: 6}},
		Remaining:   json.RawMessage(`[{"group_id":51}]`),
		Groups:      &qualityState{FailureStreak: 5, PassStreak: 4, Quality5xxEpisode: 3},
	}
	want := state
	want.Groups = &qualityState{}
	want.FailureStreak, want.PassStreak, want.Quality5xxEpisode = 0, 0, 0
	want.StateProbeModel = next.ModelID
	want.RecoveryConfig = old.PelicanConfig
	changed, err := reassignQualityTemplateState(nil, old, next, &state)
	require.NoError(t, err)
	require.False(t, changed, "state-only transfer must not change the account")
	require.Equal(t, want, state)
	old.PelicanConfig.ModelIDs[0] = "original mutated"
	old.PelicanConfig.Quality.RemoveGroupIDs[0] = 99
	require.Equal(t, []string{"old-model"}, state.RecoveryConfig.ModelIDs)
	require.Equal(t, []int64{42}, state.RecoveryConfig.Quality.RemoveGroupIDs)

	last := &service.ScheduledTestPlan{ID: 14, ModelID: "last-model", PelicanConfig: &service.PelicanTestConfig{QuestionKind: "candy"}}
	_, err = reassignQualityTemplateState(nil, next, last, &state)
	require.NoError(t, err)
	require.Empty(t, state.StateProbeModel)
	require.Equal(t, []string{"old-model"}, state.RecoveryConfig.ModelIDs, "a second transfer retains the policy that imposed the restriction")
	require.Equal(t, &end, state.RetestAfter)
	require.Equal(t, "overload", state.RetestReason)
}

func TestReassignQualityTemplateStateDoesNotCreateOwnershipFromCounters(t *testing.T) {
	old := &service.ScheduledTestPlan{ID: 12, PelicanConfig: &service.PelicanTestConfig{Quality: &service.QualityPolicy{Action: service.QualityActionEnableBPS}}}
	next := &service.ScheduledTestPlan{ID: 13, ModelID: "new-model", PelicanConfig: &service.PelicanTestConfig{QuestionKind: service.OpenAICodexStateProbeQuestionKind}}
	state := qualityState{FailureStreak: 3, PassStreak: 2, Quality5xxEpisode: 1, StateProbeModel: "stale"}
	_, err := reassignQualityTemplateState(nil, old, next, &state)
	require.NoError(t, err)
	require.Equal(t, qualityState{}, state)
	require.False(t, hasTransferableQualityState(&state))
}

func TestReassignQualityTemplateStateRejectsMalformedModelSnapshots(t *testing.T) {
	old, next := &service.ScheduledTestPlan{ID: 12}, &service.ScheduledTestPlan{ID: 13}
	state := qualityState{Models: &qualityState{ModelApplied: map[string]json.RawMessage{"sol": json.RawMessage(`{"reason":`)}}}
	_, err := reassignQualityTemplateState(nil, old, next, &state)
	require.ErrorContains(t, err, `transfer model ownership snapshot: decode model "sol"`)
}
