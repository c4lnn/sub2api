# Tasks

## 1. 改名标记与匹配

- [x] 1.1 新增 `quality_rule_template_accounts.name_reconcile_pending` 的迁移、候选查询索引与名称变更触发器。在 `quality_rule_template_integration_test.go` 增加真实数据库用例，验证单条编辑与批量改名都进入同步，回滚的改名、保存同一名称、仅更新账号状态或模板筛选均不会触发解绑，历史关联不会因升级被清理。
- [x] 1.2 从 `accountListFilteredQuery` 复用名称/ID 搜索，供 `qualityRuleTemplateRepository` 核对当前名称。在模板集成用例覆盖大小写不敏感的包含匹配、`#ID`、未配置名称条件，以及改名后仍匹配 A 时复用原计划和排程。

## 2. 安全解绑

- [x] 2.1 在模板仓库实现锁内检查并原子删除旧关联、计划。复用 `deleteScheduledTestPlanTx` 的模型所有权保护，另检查租约及停调度、移组、BPS 的归属。集成用例验证各类未恢复处置（含模型冷却、并发恢复和实时归属标记）及有效租约会阻止解绑；没有所有权时不因历史计数、过期静置或账号被手工停调而阻止。验证删除与解绑同成同败，账号设置、共享模板和其他账号的计划保持不变。
- [x] 2.2 验证等待效果：保留原计划、处置归属和复测时间；过载静置到期、复测失败、规则暂停或自动恢复关闭不能替代实际恢复。验证改回 A 时保留原计划，恢复或既有人工解除后才允许解绑，旧租约失效后不能再写入处置。

## 3. 后台补建与使用说明

- [x] 3.1 在 `SyncQualityTemplates` 的类别占位快照前执行解绑检查，`CreateLinkedPlan` 在提交前复核目的规则的名称匹配。扩展服务与 PostgreSQL 用例，验证 A → B 新计划使用 B 的 Cron、无 B 时停止该计划且可改回 A、等待期间 A → B → C 只按 C 补建、旧快照和重复同步不创建重复或已不匹配的计划。核对同类占位、模板顺序、禁用或不适用的目标、独立规则以及手工删除后不补建的原有行为。
- [x] 3.2 更新 `docs/account-quality-operations.md`，以 `A-001` → `B-001` 的示例说明后台同步、处置未解除时保留旧规则、无匹配时停止原检测、手工删除与自动解绑的区别，以及暂停或关闭自动恢复的影响。对照改名和恢复用例核对文档说明，不新增待切换界面或强切入口。

## 4. 集成验证

- [x] 4.1 在 `backend/` 运行 `go test ./internal/service -run '^Test(QualityTemplate|ProvideScheduledTestServiceWiresTemplateRepository)' -count=1`，并在现有 PostgreSQL/Redis 集成环境运行 `go test -tags=integration ./internal/repository -run '^TestQualityRuleTemplate(Rename|FollowsGroupAccounts)' -count=1 -v`，确认改名、恢复、分配和原有模板补建用例实际执行并通过。
