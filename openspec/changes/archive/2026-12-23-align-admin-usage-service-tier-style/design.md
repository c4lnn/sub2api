# Design

## Context

动机见[提案](proposal.md)，可见行为见[增量规格](specs/admin-usage-service-tier/spec.md)。`UsageTable.vue` 的模型主值和档位主值目前都在 `text-xs` 容器内，但模型单行分支用行内主值，档位列无差异时仍使用块级主行。`DataTable.vue` 的桌面模式使用表格单元格，手机模式使用标签与值分列的卡片，两种布局不能套用同一条居中规则。

`UsageFilters.vue` 位于明细卡片内，由用量、错误请求和排行页签复用。`UsageView.vue` 的明细和 Excel 导出都使用 `buildUsageListParams`，统计和图表走独立读接口，清理请求只接受自己的字段白名单。网关已将已知出站档位写入 `usage_logs.outbound_service_tier`，包括 `auto` 和 `scale`，无需从计费字段或响应字段反推。

## Goals / Non-Goals

**Goals:** 在档位插槽内匹配模型主值的排版基准；让明细和导出对同一个出站档位条件得到一致记录。

**Non-Goals:** 不重构模型列或通用 `DataTable`；不修改档位的采集与落库、单元格文案、列设置、Excel 列或计费用的 `service_tier`；不增加统计、图表或清理的档位查询维度。

## Decisions

1. 在 `UsageTable.vue` 的 `cell-outbound_service_tier` 中，沿用 `cell-model` 的主值结构和现有字号、行高、字重及浅色／深色配色。单行分支使用与模型一致的行内主值，不单独提升到 `text-sm`，不为了共享结构而重写模型分支。显示值和分支沿用 `outboundServiceTierLabel` 与 `hasDifferentUpstreamServiceTier`。
2. 差异信息接在主值下方，沿用模型不一致提示的间距、缩进、橙色文字和小标签规格。保留档位自己的本地化文字、换行边界和标签不拆行约束。以内容决定单元格高度，不用固定高度或截断换取对齐。
3. 桌面档位保持与表头左对齐，使用表格自身纵向布局让整个内容块居中；若需显式指定，只用 `UsageView.vue` 的该列配置，不改通用表格默认值。手机卡片仍在左侧显示字段名、右侧显示值；不把桌面横向或垂直布局强加到卡片。

```text
Desktop, same tier:       Model       | Outbound tier  | Reasoning
                          gpt-5.6     | Fast           | High

Desktop, different tier:              | Fast
                          gpt-5.6     |                | High
                                      |   -> Upstream response: Standard [Different tier]

Phone card:               Model                         gpt-5.6
                          Outbound tier                    Fast
                                  -> Upstream response: Standard
                                                [Different tier]
                          Reasoning                        High
```

4. 在 `UsageFilters.vue` 中按 `mode === 'usage' && !observerMode` 显示现有 `Select`，使用关联标签和与相邻筛选一致的高度、字号、间距。保持控件顺序，桌面随现有筛选行换行，手机沿用整行布局；刷新、重置、导出、清理仍在原操作区。沿用 `admin.usage.outboundServiceTier` 和 `getUsageServiceTierLabel`，仅新增「全部档位」「未采集」及清理不可用原因的中英文文案。在筛选标签旁按现有规则接入独立的 `NewFeatureBadge`，登记 ID `usage-outbound-service-tier-filter`，不重用档位列提示 ID。

```text
Desktop: ... | Platform | Model | Outbound tier | Account | ...
                                           [Refresh] [Reset] [Cleanup] [Export]

Phone:        Model          [ ... v ]
              Outbound tier  [ All tiers v ]
              Account        [ Search ]
              ...
              [Refresh] [Reset] [Cleanup] [Export]
```

5. 在 `UsageView.vue` 复用现有筛选重置和明细分页流程，在 `buildUsageListParams` 中仅为管理请求携带 `outbound_service_tier`。Excel 开始导出时沿用一次参数快照，后续页保留该条件。`loadStats` 目前展开共享筛选对象，须显式确保统计和观察员请求不带该参数；趋势、模型分布、分组分布、错误和排行保留各自的原参数。切页签只隐藏控件，不把档位条件传给其他页签。所选档位非空时，在操作区说明为何不能清理，并在 `openCleanupDialog` 同时检查，防止删除范围与所见明细不一致。
6. 在管理端 `UsageHandler.List` 归一并校验参数，使用 `usagestats.UsageLogFilters` 传给 `usage_log_repo_query.go` 的 `ListWithFilters`。`Standard` 匹配 `''`、`default`、`standard`；`Fast` 匹配 `priority`、`fast`；其他具体档位匹配相应的小写落库值；`uncaptured` 使用 `IS NULL`。实际出站值已在网关归一，不在列上逐行计算或用 `COALESCE` 合并空串与 `NULL`。将参数化条件与现有 `WHERE` 组合，供分页读和 `exact_total` 计数共用；保留普通明细的快速分页策略，导出继续使用精确总数。不新增数据库迁移或索引。

## Risks / Trade-offs

- [模板相似不代表渲染对齐] → 浏览器对比两列主值的计算字号、行高、字重、颜色，以及同行单元格与档位内容块的垂直中心；用另一列撑高该行，排除所有单元格恰好等高的假通过。
- [长响应值或英文标签挤压卡片] → 验收窄桌面与手机卡片中的长档位名，确认文字可换行、标签不拆开、列设置仍可操作。
- [隐藏的档位条件影响其他页面结果或清理范围] → 档位只传给管理明细与导出，启用时封锁清理入口；用带有效档位选择的页签切换及清理用例锁定边界。
- [档位条件在分页或导出间丢失] → 以同一查询构造和服务端条件覆盖列表及导出全页，使用混合档位的跨页样本验证。
