# Tasks

## 1. 定时检测准入与收尾

- [x] 1.1 在 `runPelicanPlan` 申领后增加普通 Cron 轮次的账号状态检查。用 `TestQualityErrorAccount*` 执行器用例验证：申领后变为 `error` 的 401 和非 401 账号在清理关闭（含旧规则缺省）时均不访问目录、探针、答题或判题；`active` 但已关调度仍能复测；立即执行、5xx、专用准入和启用清理的规则走原路径；正常账号检测中途收到 401 时保留原结果。在 `backend/` 运行 `go test ./internal/service -run '^(TestQualityErrorAccount|TestIssue817RunnerRechecksQuotaAfterClaim|TestQuality5xxRunPreservesFutureScheduleAndUsesNormalResults|TestQualityOAuth401|TestQualityLiveModelListCredentialErrorIsStructured)' -count=1`。
- [x] 1.2 在仓储实现账号级跳过的单条记录和租约收尾，保留 `last_run_at`、已排 `next_run_at` 和处置归属。增加 `TestQualityErrorAccount*` 数据库用例，验证相邻 Cron 各记一次、恢复后只执行下一次、待处理 5xx 仍能申领、过期租约和并发保存不会写入旧记录或释放新租约。在隔离的 PostgreSQL/Redis 测试环境中运行 `go test -tags=integration ./internal/repository -run '^(TestQualityErrorAccount|TestIssue817QuotaSkipPreservesPending5xxExecution|TestQualityRetestRestBlocksEveryClaimUntilDeadline|TestQualityOverloadRetestUsesLaterTime|TestQualityOAuth401SixRoundsSurvivePruningAndDeleteOnlyRule)' -count=1 -v`，确认目标用例实际执行。
- [x] 1.3 更新 `docs/account-quality-operations.md`，说明清理关闭时的定时跳过、恢复后的首次检测，以及手动和 5xx 不受影响；对照规格和现有 401、复测静置章节核对术语和边界。

## 2. 运营记录

- [x] 2.1 在 `ListQualityHistory` 将 `account_status_error` 汇总为整轮跳过，保持现有 API 字段。通过 `TestQualityErrorAccount*` 用例检查多模型及并行计划只返回一个跳过结果、零已执行样本、不产生质量判定，并验证普通的部分轮次不会因此被误判为通过。
- [x] 2.2 更新 `AccountQualityView.vue` 与 `zh`、`en` 的 `qualityOps` 词条。列表和详情复用现有中性状态及跳过原因区域；不显示失败计数、虚构样本或动作。扩展 `AccountQualityView.spec.ts` 验证列表、详情、过滤及模型目录失败渲染不变，在 `frontend/` 运行 `pnpm exec vitest run src/views/admin/__tests__/AccountQualityView.spec.ts` 和 `pnpm run check:i18n`。

## 3. 页面验收

- [x] 3.1 在浏览器用隔离的定时规则触发一轮账号错误跳过，再打开实际运营记录。分别在 `1440×900` 和 `390×844` 核对状态、跳过原因和无失败计数；用键盘打开详情并切换到一条既有模型目录跳过记录，确认两种原因不混淆，文案可读且原有导航位置和焦点顺序不变。
