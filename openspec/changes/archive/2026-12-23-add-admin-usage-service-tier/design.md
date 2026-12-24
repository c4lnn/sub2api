# Design

## Context

范围见[提案](proposal.md)，展示和接口契约见[增量规格](specs/admin-usage-service-tier/spec.md)。

`OpenAIForwardResult.ServiceTier` 在转发结束时来自最终出站请求，`UpstreamResponseServiceTier` 来自上游声明。`OpenAIGatewayService.RecordUsage` 按现有账号规则和轮次用量计算结算档位，再写入 `UsageLog.ServiceTier`。因此 `usage_logs.service_tier` 及费用详情不能作为出站档位来源。`upstreamResponseModelObserver` 已区分流式终态与非终态回显，当前供结算使用的档位归一会丢弃未知值。

## Goals / Non-Goals

**Goals:** 档位在实际转发时采集、随同一条用量记录保存，管理端读两项观测值，不重新执行路由或结算决策。

**Non-Goals:** 不改变网关转发、账号档位配置、档位结算、优惠或费用显示口径。不把 Anthropic `usage.speed` 等其他协议元数据当作 OpenAI `service_tier`，也不为没有 OpenAI 转发证据的用量补值。

## Decisions

### 1. 在转发结果上保留独立、同源的档位观测

- 出站值复用各转发路径当前从最终报文提取 `ServiceTier` 的位置，在结算重写 `result.ServiceTier` 前保留快照。仅在有实际出站证据的 OpenAI 协议调用上标记已采集；空字符串只用于确定报文未携带档位的情况。不能根据入口、账号平台或结算字段倒推。
- 响应展示沿用 `upstreamResponseModelObserver` 的取值时机：Responses 使用终态字段，Chat Completions 使用响应体或一致的流式声明。复用已解析的字符串字段，保留一份只供展示的声明值，不改变 `UpstreamResponseServiceTier` 的过滤、归一或结算语义。未知档位名可展示；空值、非字符串、含控制字符或超出 64 字符的声明不落库。不保存整段请求或回包。
- HTTP Responses、Chat Completions 直发及协议转换、WebSocket 各转发模式和 Excel BPS 的直接终态采集都使用同一口径。重试使用本次尝试的观测。内部多轮路径（如 `codex_video_read_bridge.go`）从已计入用量的同一轮取一对档位，不能将最后一次构造的出站请求与先前轮次的响应拼接。`RecordUsage` 只复制观测字段，现有逐轮计费逻辑不读取它们。

### 2. 用两项可空字段持久化观测，结算字段保持原义

在 `usage_logs` 添加可空的 `outbound_service_tier` 和 `upstream_response_service_tier`，与现有 `service_tier` 并存。若复用 `service_tier`，普通账号降档的旧行会被误读为曾按低档出站。两项字段不参与筛选或排序，不加索引。

| 字段 | 值 | 含义 |
| --- | --- | --- |
| `outbound_service_tier` | `NULL` | 没有出站采集证据，不推断 |
| `outbound_service_tier` | `''` | 已观测到最终请求未携带该字段 |
| `outbound_service_tier` | 非空 | 最终出站档位 |
| `upstream_response_service_tier` | `NULL` / 非空 | 无可用声明 / 上游声明 |

在 `usage_log_repo_insert.go` 的直接、批量和 best-effort 写入及 `usage_log_repo_query.go` 的列清单、扫描上统一两字段顺序。保留出站空字符串的有效性，不经过会将空字符串压成 `NULL` 的 `nullString`，也不修改该工具函数的其他调用。

### 3. 在管理列表响应边界增加字段

`adminUsageLogResponses` 在构建 `/api/v1/admin/usage` 输出时填充管理 DTO 的两项可选观测字段；`scopedAdminUsageLogResponse` 在已有用量行字段白名单中加入同样的键，并保留现有资源脱敏。空字符串必须能序列化，`NULL` 时省略键。

观察员列表和详情复用 `UsageLogFromServiceAdmin`，因此共享转换器不默认填充新字段。普通用户和观察员接口原样返回，不能只靠前端隐藏列来隔离字段。

### 4. 在现有列设置和模型视觉样式中增加一列

`UsageView.vue` 仅在管理模式下将 `outbound_service_tier` 插入 `model` 与 `reasoning_effort` 之间。复用现有列设置和存储键，不重置管理员已保存的隐藏列。`UsageTable.vue` 仅为配置该列的页面渲染单元格，复用现有档位名称。缺失的出站观测显示 `—`；表示已确认未发送的空字符串按 `Standard` 展示和比较。默认档展示和别名比较不改变落库值。档位不同时，次行沿用「模型不一致」的缩进、橙色文字和标签样式，标签文案为「档位不一致」。

```text
Desktop: ... | Model   | Outbound tier                                     | Reasoning |
             | gpt-5.6 | Fast                                              | High      |
             | gpt-5.6 | Fast                                              | High      |
             |         |   -> Upstream response: Standard [Different tier] |           |

Narrow table: [Filters] [Column settings]
              [ ... | Model | Outbound tier | ... ] -->
Phone card:   Model          gpt-5.6
              Outbound tier  Fast
                             -> Upstream response: Standard
                                [Different tier]
              Reasoning      High
```

桌面表格的模型列保留原样，出站档位沿用表格默认的垂直居中；出现响应次行时，整个单元格内容作为整体居中。窄桌面视口只在表格容器内横向滚动，手机端沿用卡片布局。长档位名在单元格内换行，不裁切；标签保持完整，空间不足时整体换行。费用详情仍读 `service_tier`。

在管理用量页的现有列设置入口接入 `NewFeatureBadge`，使用独立稳定 ID `usage-outbound-service-tier-column`。不在每一行重复提示，不复用用户名列提示 ID，不在观察员模式或错误页签展示。

## Risks / Trade-offs

- [展示值误入扣费] → 保留既有 `ServiceTier`、`UpstreamResponseServiceTier` 和逐轮结算输入；用降档及账号启用响应升档的实际扣费回归锁定原行为。
- [错把旧记录或回包早期回显当作证据] → 区分 `NULL` 和空字符串，仅采纳对应协议有效的响应声明，并保证重试、轮次间不拼接观测。
- [新增字段意外穿透观察员响应] → 仅在管理列表响应边界赋值，分别验证普通管理、受限管理、观察员和普通用户路径。

## Migration Plan

1. 增量迁移先加两个可空字段，不设默认值、不回填旧记录；按现有迁移流程确认历史数据保留。
2. 部署后端和前端。混合版本期间，旧节点写入的记录继续显示 `—`，新节点写入的观测正常显示；兼容没有新字段的旧 API 响应。
3. 回滚只需恢复应用版本，保留新增列和记录。不回滚或重算既有扣费。
