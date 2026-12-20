package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type reusePlanRepo struct {
	service.ScheduledTestPlanRepository
	plan  *service.ScheduledTestPlan
	saved *service.ScheduledTestPlan
}

func (r *reusePlanRepo) GetByID(context.Context, int64) (*service.ScheduledTestPlan, error) {
	return r.plan, nil
}

func (r *reusePlanRepo) Update(_ context.Context, plan *service.ScheduledTestPlan) (*service.ScheduledTestPlan, error) {
	r.saved = plan
	return plan, nil
}

func TestQualityOverloadRetestAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"", 10}, {"0", 0}, {"1", 1}, {"17", 17}, {"10080", 10080},
		{"-1", -1}, {"1.5", -1}, {"10081", -1},
	} {
		t.Run("minutes_"+tc.value, func(t *testing.T) {
			old := 29
			repo := &reusePlanRepo{plan: &service.ScheduledTestPlan{
				ID: 7, AccountID: 42, ModelID: "test-model", MaxResults: 100, CronExpression: "0 * * * *",
				PelicanConfig: &service.PelicanTestConfig{Quality: &service.QualityPolicy{Action: "disable_scheduling", OverloadRetestMinutes: &old}},
			}}
			h := NewScheduledTestHandler(service.NewScheduledTestService(repo, nil))
			r := gin.New()
			r.PUT("/plans/:id", h.Update)
			field := ""
			if tc.value != "" {
				field = `,"overload_retest_minutes":` + tc.value
			}
			body := `{"pelican_config":{"question_kind":"candy","prompt":"Question","reasoning_effort":"high","parallel_count":1,"quality":{"action":"disable_scheduling","expected_answer":"42","retest_rest_minutes":2880` + field + `}}}`
			req := httptest.NewRequest("PUT", "/plans/7", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if tc.want < 0 {
				require.Equal(t, 400, w.Code, w.Body.String())
				require.Nil(t, repo.saved)
				return
			}
			require.Equal(t, 200, w.Code, w.Body.String())
			var returned service.ScheduledTestPlan
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &returned))
			for _, plan := range []*service.ScheduledTestPlan{repo.saved, &returned} {
				require.Equal(t, 2880, plan.PelicanConfig.Quality.RetestRestMinutes)
				require.Equal(t, &tc.want, plan.PelicanConfig.Quality.OverloadRetestMinutes)
			}
		})
	}
}

func TestQualityReuseUpdateKeepsTargetIdentityAndForwardsOwnershipOption(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, preserve := range []bool{false, true} {
		t.Run(fmt.Sprint(preserve), func(t *testing.T) {
			repo := &reusePlanRepo{plan: &service.ScheduledTestPlan{ID: 7, AccountID: 42, ModelID: "test-model", Enabled: false, MaxResults: 100,
				CronExpression: "*/30 * * * *", PelicanConfig: &service.PelicanTestConfig{QuestionKind: "candy", Prompt: "Question", ReasoningEffort: "high", ParallelCount: 1,
					Quality: &service.QualityPolicy{Action: "disable_scheduling", ExpectedAnswer: "42"}}}}
			minutes := 17
			repo.plan.PelicanConfig.Quality.OverloadRetestMinutes = &minutes
			h := NewScheduledTestHandler(service.NewScheduledTestService(repo, nil))
			r := gin.New()
			r.PUT("/admin/scheduled-test-plans/:id", h.Update)
			body := fmt.Sprintf(`{"id":99,"account_id":90,"preserve_quality_state":%t,"cron_expression":"0 * * * *"}`, preserve)
			req := httptest.NewRequest("PUT", "/admin/scheduled-test-plans/7", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.NotNil(t, repo.saved)
			require.Equal(t, int64(7), repo.saved.ID)
			require.Equal(t, int64(42), repo.saved.AccountID)
			require.Equal(t, preserve, repo.saved.PreserveQualityState)
			require.Equal(t, 17, repo.saved.PelicanConfig.Quality.OverloadRetestIntervalMinutes())
			require.NotContains(t, w.Body.String(), "preserve_quality_state", "request option is not persisted rule state")
		})
	}
}
