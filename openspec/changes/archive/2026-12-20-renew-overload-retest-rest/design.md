# Design

## Context

`applyQualityOutcomeTx` 在确认首次过载并关闭调度时写入静置到期时间，降智分支则对下次检测时间取 `GREATEST`。`ClaimPelican` 在申领时已将下一次检测的基础时间写入 `scheduled_test_plans.next_run_at`，执行中的 `plan.NextRunAt` 仍是申领前的值。变更动机见 [proposal.md](proposal.md)。

## Goals / Non-Goals

- 让本轮有效判定、静置期限与下次检测时间在同一事务内生效。
- 让 API、规则复用和管理端表单对显式 `0` 与缺省值采用相同语义。

## Decisions

### 在质量结果事务内计算过载排程

复用 `applyQualityOutcomeTx` 对计划版本、租约及规则状态的检查。仅对符合关闭调度条件的直连探针过载判定处理静置。`scheduling_disabled` 表示本轮取得关闭调度的所有权，`already_quarantined` 表示本规则已持有该所有权。

| 有效过载结果 | 正数静置 | 零分钟静置 |
| --- | --- | --- |
| `scheduling_disabled` | 到期时间即首次复测时间 | 使用申领后排定的 Cron 时间 |
| `already_quarantined` | `GREATEST(next_run_at, retest_after)` | 使用申领后排定的 Cron 时间 |

正数从数据库应用本轮结果时的 `clock_timestamp()` 起算，将新期限和过载原因写入 `retest_after` 和 `retest_reason`。比较使用事务内锁定行中的 `next_run_at`。这会保留已经排得更晚的检测，同时在静置到期较晚时精确顺延到到期时刻。

显式 `0` 清理过载静置期限与原因，保留关闭调度状态和 `state_probe_model`。`ClaimPelican` 和 `TriggerQuality` 从持久化期限判断是否允许在静置期间执行。到期后的恢复由 `applyQualityOutcomeWithoutRestTx` 中的探针匹配、自动恢复开关和账号恢复条件共同决定。

### 保存配置时保留已排复测

`ScheduledTestService.UpdatePlan` 会给保存请求计算新 Cron 时间。`scheduledTestPlanRepository.Update` 应在持有计划行锁时以保存前持久化的 `next_run_at` 为准，为仍启用且动作为关闭调度的规则保留未到期的过载复测。首次复测原本就等于静置到期，后续复测可能排在更晚。新的静置配置在下一次确认过载时应用。

### 复用字段并区分零与缺省

后端通过 `QualityPolicy.OverloadRetestMinutes` 的 `*int` 和 `OverloadRetestIntervalMinutes` 区分显式 `0` 与缺省 `10`，将 `validateQualityPolicy` 的下限改为 `0`。`reusableQualityConfig` 以及预设和模板沿用同一字段语义。前端在 `qualityRulePatch.ts` 中用空值合并处理缺省，校验 `0` 至 `10080` 的整数。

沿用账号质量编辑表单的两个静置字段位置。桌面并排显示，窄屏依次排列，过载字段下方用现有说明及校验位置描述 `0` 与复测排程。中英文标签使用「过载后复测静置时间」及对应英文。

## Risks / Trade-offs

- 5xx 可在 Cron 前申领复测 → 用 `ClaimPelican` 已写入的基础时间计算较晚值，并验证 `FinishTriggeredQuality` 完成后仍保留所排时间。
- 保存规则与质量结果并发 → 在同一计划行锁下判定有效静置与保存前排程。使用计划版本校验隔离旧执行结果。

## Migration Plan

沿用已保存的规则字段与静置记录。新的排程在下一次确认过载时生效。使用显式 `0` 前，所有运行质量规则的后端实例须支持零值校验。若回滚到只接受正数的版本，先将已保存的规则、预设与模板中的显式 `0` 改为 `1` 至 `10080` 的整数。旧版本在申领前也会校验该字段。
