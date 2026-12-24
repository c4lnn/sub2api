//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

// JSON lets this behavioral regression also run against the pre-platform model:
// the old model ignores Platform and must fail on the returned SQL result count.
func TestUsagePlatformHistoricalQuery(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	user := mustCreateUser(t, client, &service.User{Email: "platform-fixture@example.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "synthetic-platform-key", Name: "Fixture"})
	account := mustCreateAccount(t, client, &service.Account{Name: "Fixture", Platform: "openai"})
	group := mustCreateGroup(t, client, &service.Group{Name: "Fixture", Platform: "composite"})
	other := mustCreateGroup(t, client, &service.Group{Name: "Other fixture", Platform: "openai"})
	start := time.Now().UTC().Add(-time.Hour)
	end := start.Add(time.Hour)
	platforms := domain.ConcretePlatformIDs()
	for i, platform := range append(append([]string{}, platforms...), "") {
		for j, groupID := range []int64{group.ID, other.ID} {
			log := &service.UsageLog{UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID,
				GroupID: &groupID, RequestID: fmt.Sprintf("platform-%d-%d", i, j), Model: "internal-route", RequestedModel: "fixture-model",
				InputTokens: 10, OutputTokens: 20, TotalCost: 2, ActualCost: 1, CreatedAt: start.Add(time.Minute)}
			upstream := "upstream-fixture"
			log.UpstreamModel = &upstream
			raw, err := json.Marshal(map[string]string{"Platform": platform})
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, log))
			_, err = repo.Create(ctx, log)
			require.NoError(t, err)
			otherModel := *log
			otherModel.ID = 0
			otherModel.RequestID += "-other-model"
			otherModel.Model, otherModel.RequestedModel = "different-model", "different-model"
			_, err = repo.Create(ctx, &otherModel)
			require.NoError(t, err)
		}
	}
	// Neither current entities nor soft deletion may reclassify a stored request.
	_, err := client.Account.UpdateOneID(account.ID).SetPlatform("anthropic").SetDeletedAt(time.Now()).Save(ctx)
	require.NoError(t, err)
	_, err = client.Group.UpdateOneID(group.ID).SetPlatform("gemini").SetDeletedAt(time.Now()).Save(ctx)
	require.NoError(t, err)
	for _, platform := range append(append([]string{}, platforms...), "unknown", "") {
		t.Run(platform, func(t *testing.T) {
			filters := usagestats.UsageLogFilters{UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID,
				GroupID: group.ID, Model: "fixture-model", ModelFilterSource: usagestats.ModelSourceRequested, StartTime: &start, EndTime: &end, ExactTotal: true}
			raw, err := json.Marshal(map[string]string{"Platform": platform})
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &filters))
			want := int64(1)
			if platform == "" {
				want = int64(len(platforms) + 1)
			}
			rows, page, err := repo.ListWithFilters(ctx, pagination.PaginationParams{Page: 1, PageSize: 1}, filters)
			require.NoError(t, err)
			require.Equal(t, want, page.Total, "platform predicate must filter historical rows in SQL")
			require.Len(t, rows, 1)
			stats, err := repo.GetStatsWithFilters(ctx, filters)
			require.NoError(t, err)
			require.Equal(t, want, stats.TotalRequests)
			require.Equal(t, float64(want), stats.TotalActualCost)
			require.Equal(t, want*30, stats.TotalTokens)
			// Export uses the same repository query with exact_total and larger pages.
			exported, exportPage, err := repo.ListWithFilters(ctx, pagination.PaginationParams{Page: 1, PageSize: 100}, filters)
			require.NoError(t, err)
			require.Equal(t, page.Total, exportPage.Total)
			require.Len(t, exported, int(want))
			trend, err := repo.GetUsageTrendWithUsageFilters(ctx, start, end, "day", filters)
			require.NoError(t, err)
			require.Len(t, trend, 1)
			require.Equal(t, want, trend[0].Requests)
			for _, source := range []string{usagestats.ModelSourceRequested, usagestats.ModelSourceUpstream, usagestats.ModelSourceMapping} {
				models, err := repo.GetModelStatsWithUsageFiltersBySource(ctx, start, end, filters, source)
				require.NoError(t, err)
				require.Len(t, models, 1)
				require.Equal(t, want, models[0].Requests, "selected requested model must survive every chart grouping source")
			}
			groups, err := repo.GetGroupStatsWithUsageFilters(ctx, start, end, filters)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Equal(t, want, groups[0].Requests)
			filters.GroupID = 0
			_, allGroups, err := repo.ListWithFilters(ctx, pagination.PaginationParams{Page: 1, PageSize: 100}, filters)
			require.NoError(t, err)
			require.Equal(t, want*2, allGroups.Total)
		})
	}
}

func TestUsageOutboundServiceTierFilter(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	user := mustCreateUser(t, client, &service.User{Email: "outbound-tier-fixture@example.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "synthetic-outbound-tier-key", Name: "Fixture"})
	account := mustCreateAccount(t, client, &service.Account{Name: "Outbound tier fixture", Platform: "openai"})
	start := time.Now().UTC().Truncate(time.Second)
	model := fmt.Sprintf("outbound-tier-fixture-%d", user.ID)

	for i, name := range []string{"not-sent", "default", "standard", "priority", "fast", "flex", "ultrafast", "auto", "scale", "uncaptured", "other-model"} {
		outbound, fixtureModel := name, model
		if name == "not-sent" {
			outbound = ""
		}
		if name == "other-model" {
			outbound, fixtureModel = "auto", model+"-other"
		}
		billing, response := "default", "default"
		if name == "uncaptured" {
			billing, response = "priority", "priority"
		}
		log := &service.UsageLog{
			UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID,
			RequestID: "outbound-tier-" + name, Model: fixtureModel, CreatedAt: start.Add(time.Duration(i) * time.Second),
			ServiceTier: &billing, UpstreamResponseServiceTier: &response,
		}
		if name != "uncaptured" {
			log.OutboundServiceTier = &outbound
		}
		inserted, err := repo.Create(ctx, log)
		require.NoError(t, err)
		require.True(t, inserted)
	}

	for _, tc := range []struct {
		tier string
		want []string
	}{
		{"", []string{"uncaptured", "scale", "auto", "ultrafast", "flex", "fast", "priority", "standard", "default", "not-sent"}},
		{"standard", []string{"standard", "default", "not-sent"}},
		{"priority", []string{"fast", "priority"}},
		{"flex", []string{"flex"}},
		{"ultrafast", []string{"ultrafast"}},
		{"auto", []string{"auto"}},
		{"scale", []string{"scale"}},
		{"uncaptured", []string{"uncaptured"}},
	} {
		t.Run(tc.tier, func(t *testing.T) {
			filters := UsageLogFilters{Model: model, StartTime: &start, OutboundServiceTier: tc.tier, ExactTotal: true}
			params := pagination.PaginationParams{Page: 1, PageSize: 2, SortBy: "created_at", SortOrder: "desc"}
			var requestIDs []string
			for offset := 0; offset < len(tc.want); offset += params.PageSize {
				rows, page, err := repo.ListWithFilters(ctx, params, filters)
				require.NoError(t, err)
				require.Equal(t, int64(len(tc.want)), page.Total)
				require.Len(t, rows, min(params.PageSize, len(tc.want)-offset))
				for _, row := range rows {
					requestIDs = append(requestIDs, row.RequestID)
				}
				params.Page++
			}
			for i, name := range tc.want {
				require.Equal(t, "outbound-tier-"+name, requestIDs[i])
			}
		})
	}

	filters := UsageLogFilters{Model: model, OutboundServiceTier: "standard"}
	params := pagination.PaginationParams{Page: 1, PageSize: 1, SortBy: "created_at", SortOrder: "desc"}
	for i, name := range []string{"standard", "default", "not-sent"} {
		params.Page = i + 1
		rows, page, err := repo.ListWithFilters(ctx, params, filters)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "outbound-tier-"+name, rows[0].RequestID)
		if i < 2 {
			require.Greater(t, page.Pages, params.Page, "fast pagination must advertise the next matching page")
		} else {
			require.Equal(t, params.Page, page.Pages)
		}
	}
}

func TestUsagePlatformAllInsertPaths(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newUsageLogRepositoryWithSQL(client, integrationDB)
	stamp := fmt.Sprint(time.Now().UnixNano())
	user := mustCreateUser(t, client, &service.User{Email: "platform-paths-" + stamp + "@example.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "synthetic-paths-" + stamp, Name: "Fixture"})
	account := mustCreateAccount(t, client, &service.Account{Name: "Fixture paths", Platform: "openai"})
	t.Cleanup(func() {
		for _, cleanup := range []struct {
			query string
			id    int64
		}{
			{"DELETE FROM usage_logs WHERE user_id=$1", user.ID},
			{"DELETE FROM api_keys WHERE id=$1", key.ID},
			{"DELETE FROM accounts WHERE id=$1", account.ID},
			{"DELETE FROM users WHERE id=$1", user.ID},
		} {
			_, err := integrationDB.ExecContext(ctx, cleanup.query, cleanup.id)
			require.NoError(t, err)
		}
	})
	billingTier, outboundTier, responseTier, noTier := "default", "priority", "provider_turbo", ""
	tierCases := []struct {
		name     string
		outbound *string
		response *string
	}{
		{"observed", &outboundTier, &responseTier},
		{"not-sent", &noTier, nil},
		{"uncaptured", nil, nil},
	}
	for _, mode := range []string{"single", "batch", "best-effort-single", "best-effort-batch"} {
		t.Run(mode, func(t *testing.T) {
			logs := make([]service.UsageLog, len(tierCases))
			for i, tc := range tierCases {
				logs[i] = service.UsageLog{
					Platform: "qwen", UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID,
					RequestID: fmt.Sprintf("platform-%s-%s-%s", stamp, mode, tc.name),
					Model:     "fixture-model", CreatedAt: time.Now().UTC(),
					ServiceTier: &billingTier, TotalCost: 2.5, ActualCost: 1.25,
					OutboundServiceTier: tc.outbound, UpstreamResponseServiceTier: tc.response,
				}
			}
			switch mode {
			case "single":
				for i := range logs {
					_, err := repo.createSingle(ctx, integrationDB, &logs[i])
					require.NoError(t, err)
				}
			case "batch":
				keys := make([]string, len(logs))
				prepared := make(map[string]usageLogInsertPrepared, len(logs))
				for i := range logs {
					keys[i] = usageLogBatchKey(logs[i].RequestID, logs[i].APIKeyID)
					prepared[keys[i]] = prepareUsageLogInsert(&logs[i])
				}
				_, _, _, err := repo.batchInsertUsageLogs(integrationDB, keys, prepared)
				require.NoError(t, err)
			case "best-effort-single":
				for i := range logs {
					require.NoError(t, execUsageLogInsertNoResult(ctx, integrationDB, prepareUsageLogInsert(&logs[i])))
				}
			case "best-effort-batch":
				prepared := make([]usageLogInsertPrepared, len(logs))
				for i := range logs {
					prepared[i] = prepareUsageLogInsert(&logs[i])
				}
				query, args := buildUsageLogBestEffortInsertQuery(prepared)
				_, err := integrationDB.ExecContext(ctx, query, args...)
				require.NoError(t, err)
			}
			for i, tc := range tierCases {
				stored, err := scanUsageLog(integrationDB.QueryRowContext(ctx,
					"SELECT "+usageLogSelectColumns+" FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", logs[i].RequestID, key.ID))
				require.NoError(t, err)
				require.Equal(t, "qwen", stored.Platform)
				require.Equal(t, &billingTier, stored.ServiceTier)
				require.Equal(t, 2.5, stored.TotalCost)
				require.Equal(t, 1.25, stored.ActualCost)
				require.Equal(t, tc.outbound, stored.OutboundServiceTier, tc.name)
				require.Equal(t, tc.response, stored.UpstreamResponseServiceTier, tc.name)
			}
		})
	}
}

func TestUsageServiceTierMigrationPreservesHistory(t *testing.T) {
	ctx := t.Context()
	tx := testTx(t)
	// Reconstruct the pre-upgrade schema on a temporary copy, without altering the shared table.
	_, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE usage_logs (LIKE public.usage_logs INCLUDING DEFAULTS) ON COMMIT DROP;
		ALTER TABLE pg_temp.usage_logs DROP COLUMN outbound_service_tier, DROP COLUMN upstream_response_service_tier;
		INSERT INTO pg_temp.usage_logs (id, user_id, api_key_id, account_id, model, service_tier, total_cost, actual_cost)
		VALUES (1, 10, 20, 30, 'fixture-model', 'flex', 2.5, 1.25);
	`)
	require.NoError(t, err)

	migration, err := migrations.FS.ReadFile("441_usage_log_observed_service_tiers.sql")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(migration))
	require.NoError(t, err)

	var nullableColumns int
	require.NoError(t, tx.QueryRowContext(ctx, `
		SELECT count(*) FROM pg_attribute
		WHERE attrelid = 'pg_temp.usage_logs'::regclass
		  AND attname IN ('outbound_service_tier', 'upstream_response_service_tier')
		  AND atttypid = 'text'::regtype AND NOT attnotnull AND NOT atthasdef
	`).Scan(&nullableColumns))
	require.Equal(t, 2, nullableColumns)

	stored, err := scanUsageLog(tx.QueryRowContext(ctx, "SELECT "+usageLogSelectColumns+" FROM pg_temp.usage_logs WHERE id=1"))
	require.NoError(t, err)
	require.Nil(t, stored.OutboundServiceTier)
	require.Nil(t, stored.UpstreamResponseServiceTier)
	require.NotNil(t, stored.ServiceTier)
	require.Equal(t, "flex", *stored.ServiceTier)
	require.Equal(t, 2.5, stored.TotalCost)
	require.Equal(t, 1.25, stored.ActualCost)
}
