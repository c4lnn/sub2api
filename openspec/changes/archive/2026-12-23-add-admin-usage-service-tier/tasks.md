# Tasks

## 1. 用量记录存储

- [x] 1.1 为 `usage_logs` 增加两个可空观测字段。按 `backend/migrations/README.md` 在隔离 PostgreSQL 上从旧 schema 升级，验证新增列允许 `NULL`、不回填历史记录、旧结算档位和金额不变。
- [x] 1.2 更新 `UsageLog`、`prepareUsageLogInsert`、全部单条／批量及 best-effort 写入、`usageLogSelectColumns` 和 `scanUsageLog`。扩展 `TestUsagePlatformAllInsertPaths` 的定向 PostgreSQL 验证，确保各路径均能读回非空档位，且已确认未发送的空串与历史 `NULL` 不混淆。运行已有的 `TestUsageLogStaticInsertShape_PlaceholdersMatchArgTypes`，确认静态 SQL 占位符没有遗漏。

## 2. OpenAI 上游观测

- [x] 2.1 在现有 HTTP Responses、Chat Completions 及协议转换、passthrough 的最终出站与响应处理处采集档位。扩展 `openai_fast_service_tier_test.go` 覆盖别名归一、强制改档、过滤后未发送、无响应档位及重试不继承前次观测；用 SSE 用例覆盖终态优先、终态无 `model`、只见早期回显和未知档位仅进入展示。
- [x] 2.2 接入 WebSocket 各转发模式和 Excel BPS 终态采集，在 `RecordUsage` 使用独立观测写入，内部多轮使用最后一个计入用量且有采集证据的轮次。定向测试 WebSocket 按帧过滤、多轮档位不串、终态档位与最终出站匹配，以及异常声明不覆盖结算输入。
- [x] 2.3 保持 `ResolveOpenAIServiceTierBilling` 和结算路径不变。扩展并运行 `openai_gateway_record_usage_test.go` 的直连降档、`ultrafast_response_usage_test.go` 的账号响应档位结算及 `free_ultrafast_customer_cost_test.go` 的优惠用例，验证观测可记录且结算用 `service_tier`、费用及余额／配额扣减仍使用原口径。覆盖回包 `standard` 可以用于展示、但不因被展示而触发原本没有的降档。

## 3. 管理接口

- [x] 3.1 在 `/api/v1/admin/usage` 列表构造处填充可选档位字段，并在 `scopedAdminUsageLogResponse` 的既有白名单中公开。用管理接口和 `scoped_admin_usage_response_test.go` 覆盖已采集值、显式空串、历史字段缺失及关联资源仍被脱敏；验证普通用户、观察员的列表和详情均不含新字段，原 `service_tier` 不变。

## 4. 管理端列和文档

- [x] 4.1 更新 `AdminUsageLog` 类型、`UsageView.vue` 和 `UsageTable.vue`，复用列设置、档位文案和模型列样式，补齐中英文。运行 `UsageTable.spec.ts`、`UsageView.spec.ts`、`check:i18n` 和类型检查，覆盖列顺序、隐藏状态持久化、相同与不同、未知声明、未发送、历史缺失和观察员隐藏。
- [x] 4.2 在列设置入口接入 `usage-outbound-service-tier-column` 提示。验证关闭新提示后刷新不重现、不影响用户名列提示，也不影响列显隐。更新 `docs/openai-ultrafast-billing.md` 对新列与结算档位的说明，核对根 `README.md` 及免费档位、可信中转的计费说明仍与现有行为一致。

## 5. 跨层和界面验收

- [x] 5.1 在真实浏览器用桌面和窄屏视口核对「模型 / 出站档位 / 推理强度」的位置、上下行对齐、长档位名换行、窄屏表格滚动和列设置可达性。实际切换列显隐并刷新，确认表格外的布局和其他列设置不受影响。
- [x] 5.2 在隔离环境用可控上游响应走通一次 OpenAI 请求：最终出站 `priority`、响应 `default`。从实际发出的请求、`usage_logs`、管理 API 到页面核对档位，确认费用详情和实际扣款仍按普通账号原规则结算；同页核对升级前旧行不显示推断档位。
