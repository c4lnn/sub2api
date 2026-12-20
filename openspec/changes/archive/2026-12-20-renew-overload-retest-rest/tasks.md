# Tasks

## 1. 配置校验与复用

- [x] 1.1 在 `validateQualityPolicy` 接受 `0` 至 `10080` 的整数分钟。更新 `quality_retest_rest_test.go` 和 `scheduled_test_reuse_handler_test.go`，验证显式 `0` 正常保存与返回，缺省为 `10`，负数、小数和超出上限的输入被拒绝。
- [x] 1.2 在现有 `quality_rule_preset_test.go` 和 `quality_rule_template_test.go` 用例中验证规则的显式 `0` 在保存预设、读取预设和应用模板时按原值传递。在 `backend/` 运行 `go test -tags=unit ./internal/service ./internal/handler/admin -run 'TestQuality(OverloadRetest|RetestRest|PresetSavesOnlyReusableConfiguration|TemplateCoversMatchingAndLaterAccounts)' -count=1`。

## 2. 排程与静置状态

- [x] 2.1 在 `applyQualityOutcomeTx` 根据过载判定与关闭调度所有权刷新静置。更新 `quality_retest_rest_integration_test.go`，证明首次正数按到期时间复测，再次过载正数按较晚时间排程且刷新到期时间，覆盖已排时间较晚和新到期较晚两种情形。首次与复测配置为 `0` 均验证 Cron 时间及静置状态。区分无法判断沿用原记录和转换为降智后使用降智静置。
- [x] 2.2 在 `scheduledTestPlanRepository.Update` 锁定计划并保留活动过载静置对应的已排复测。用集成用例验证修改 Cron 或静置时间时保留首次复测时间及晚于静置到期的后续复测时间，并验证保存的 `0` 在下一次确认过载时应用。
- [x] 2.3 验证 `FinishPelican` 与 `FinishTriggeredQuality` 收尾后的排程，以及静置期间 Cron、手动和 5xx 触发的限制、计划版本与租约校验、到期后账号仍关闭调度及原直连探针确认满血后的恢复。使用现有 Docker 测试环境或隔离的 PostgreSQL 和 Redis 测试端点，在 `backend/` 运行 `go test -tags=integration ./internal/repository -run '^TestQuality(Overload|RetestRest)' -count=1 -v`，确认目标用例实际执行。

## 3. 管理端配置

- [x] 3.1 在 `qualityRulePatch.ts` 接受显式 `0`，用 `qualityRulePatch.spec.ts` 验证 `0` 在构造请求、复制和批量复用时保留，缺省值仍为 `10`。
- [x] 3.2 更新 `AccountQualityView.vue` 的输入范围和 `qualityOps.ts` 中英文文案。验证 `0` 能通过表单保存并在重新打开时显示，越界与小数显示字段错误。运行 `pnpm --dir frontend exec vitest run src/utils/__tests__/qualityRulePatch.spec.ts src/views/admin/__tests__/AccountQualityView.spec.ts src/i18n/__tests__/localeKeyCompleteness.spec.ts`。
- [x] 3.3 在浏览器的桌面和窄屏视口通过账号质量规则表单操作。验证静置输入和说明可读、键盘可聚焦并提交 `0`、非法输入提示显示在字段旁，修正后可提交。
