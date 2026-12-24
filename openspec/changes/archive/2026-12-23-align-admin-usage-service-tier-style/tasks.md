# Tasks

## 1. 出站档位单元格

- [x] 1.1 按 [design.md](design.md) 调整 `UsageTable.vue` 的 `cell-outbound_service_tier`，不改模型模板或档位比较。将 `UsageTable.spec.ts` 的档位断言改为按单元格内容和差异标签验证，不绑定 `div` 层数；保留同档（含别名）、异档（含未知响应值）、未声明响应、确认未发送显示 `Standard`、无观测显示 `—` 的覆盖。进入 `frontend`，运行 `corepack.cmd pnpm@9.15.9 exec vitest run src/components/admin/usage/__tests__/UsageTable.spec.ts src/views/admin/__tests__/UsageView.spec.ts`、`corepack.cmd pnpm@9.15.9 run typecheck` 及 `corepack.cmd pnpm@9.15.9 exec eslint src/components/admin/usage/UsageTable.vue src/components/admin/usage/__tests__/UsageTable.spec.ts`。若需修改 `UsageView.vue` 的档位列对齐配置，将该文件纳入 ESLint 检查。

## 2. 服务端明细筛选

- [x] 2.1 在 `UsageHandler.List` 解析 `outbound_service_tier` 并传给 `UsageLogFilters`。用 `TestAdminUsageOutboundServiceTierFilter` 验证未传、空值、大小写和两组别名、`auto` / `scale`、`uncaptured`、非法值 `400`，以及现有条件仍保留。进入 `backend`，运行 `go test ./internal/handler/admin -run '^TestAdminUsageOutboundServiceTierFilter$' -count=1`。
- [x] 2.2 在 `ListWithFilters` 的共用 `WHERE` 加出站档位条件，保留普通分页策略和导出的精确计数。在 PostgreSQL 中用混合出站、响应、结算档位的记录验证每个筛选选项、空串与 `NULL`、组合筛选、分页和导出总数，且非档位查询仍返回原范围。进入 `backend`，运行 `go test -tags=integration ./internal/repository -run '^TestUsageOutboundServiceTierFilter$' -count=1 -v`（确认用例未跳过）及 `golangci-lint run ./internal/handler/admin ./internal/pkg/usagestats ./internal/repository`。

## 3. 管理端筛选区与文档

- [x] 3.1 在 `UsageFilters.vue` 的模型后添加可键盘操作的档位下拉及中英文文案，登记独立提示 ID。扩展 `UsageFilters.spec.ts`，验证选项与清除行为，且观察员、错误请求、排行及清理弹窗不显示；验证关闭新提示后刷新仍隐藏，不影响档位列已有提示。
- [x] 3.2 在 `UsageView.vue` 和管理用量查询类型中接通档位条件、清理限制和说明。扩展 `UsageView.spec.ts`，覆盖选择后回到第 1 页、排序／翻页／刷新保留条件、导出跨页且使用开始时的条件、重置后恢复、切换页签以及选中时无法打开清理。断言其他查询和观察员链路不携带新参数。与 1.1 的检查合并运行定向 ESLint 和三个相关 Vitest 文件，运行 `corepack.cmd pnpm@9.15.9 run typecheck` 与 `corepack.cmd pnpm@9.15.9 run check:i18n`。
- [x] 3.3 同步 `docs/openai-ultrafast-billing.md` 的用量页说明，写明筛选匹配出站而非响应或计费、`Standard` 与「未采集」差别、适用范围和清理限制；将说明与页面选项、位置和导出结果逐项对照。

## 4. 浏览器验收

- [x] 4.1 在本地管理端「使用记录」用已知档位样例，对照 [spec.md](specs/admin-usage-service-tier/spec.md) 验证同档、异档和无观测。桌面浅色和深色模式下比较模型与档位主值的计算字号、行高、字重和颜色；让相邻列撑高表格行，确认档位单行及异档内容块整体分别与本单元格的垂直中心对齐，模型样式和费用详情不变。
- [x] 4.2 在窄桌面和手机卡片验证长上游档位名完整可读、标签不拆行，表格横向滚动不撑宽页面。实际切换「出站档位」列的显隐并刷新，确认列仍处于「模型」之后、显隐状态仍保留，其他列设置不变。
- [x] 4.3 在桌面和手机宽度验收筛选框位于模型与账户之间、可以用键盘选择和清除、不挤出操作区。用固定日期及可区分的档位记录实际切换 `Fast`、`Standard`、「未采集」和「全部档位」，核对列表跨页和 Excel 的请求 ID；切换到错误请求和排行再返回，检查筛选可见性与选择保留。对照顶部统计不随档位变动，检查清理在选中档位时不可用、解除后恢复既有规则。
