# Spec Delta

## Purpose

让有权查看管理用量记录的管理员区分网关实际发给上游的服务档位和上游响应声明的档位，用于核对请求改写与供应商回包；档位观测不是实际加速或结算档位的证明。

## ADDED Requirements

### Requirement: 记录同一上游调用的出站和响应档位

对通过 OpenAI 协议转发且有实际出站证据的用量记录，系统 SHALL 分开记录最终发送的 `service_tier` 和同次上游响应声明的 `service_tier`。出站值以分组强制、全局过滤和协议转换后的请求为准。未获得响应档位时 MUST 保持缺失，不以出站值、客户端输入或结算档位填充。

#### Scenario: 客户端档位被改写或过滤

- **WHEN** 客户端请求 `priority`，实际发送的请求因策略改为 `ultrafast` 或移除了 `service_tier`
- **THEN** 用量记录的出站档位分别为 `ultrafast` 或已确认未发送，不能仍显示 `priority`

#### Scenario: Responses 流终态声明不同档位

- **WHEN** `response.created` 回显 `priority`，后续终态声明 `default` 且不重复声明模型
- **THEN** 该记录的响应档位为 `default`；仅有非终态回显时不将它当成响应档位

#### Scenario: 重试切换上游

- **WHEN** 第一次上游尝试不计入本条用量，后续成功尝试的出站档位或响应档位与第一次不同
- **THEN** 该记录只用后一次尝试的出站和响应档位，不沿用第一次的值

#### Scenario: 单条记录汇总多轮上游用量

- **WHEN** 一条用量记录汇总了多个具有不同档位的 OpenAI 协议轮次
- **THEN** 出站与响应档位取自最后一个计入该记录且有档位采集证据的轮次，不将不同轮次的档位配成一对

### Requirement: 管理端使用记录可对照两个档位

管理端「使用记录」SHALL 在「模型」之后默认显示可通过列设置隐藏的「出站档位」列。首行显示出站值；确认未发送档位时 SHALL 按 `Standard` 展示和比较，没有出站观测时 SHALL 显示 `—`。仅当上游声明的档位不同时，SHALL 按「模型不一致」的样式，在次行用橙色缩进显示「↳ 上游响应：…」和「档位不一致」标签。比较时归一大小写及档位别名，已知档位使用现有档位名称。

#### Scenario: 上游响应同档或返回别名

- **WHEN** 新记录出站为 `priority`，上游返回 `priority` 或同档别名 `fast`
- **THEN** 该单元格只显示 `Fast`，没有第二行

#### Scenario: 上游响应不同档或未收录的档位名

- **WHEN** 出站为 `priority`，上游声明 `default` 或非空有效档位 `provider_turbo`
- **THEN** 首行显示 `Fast`，次行分别显示「↳ 上游响应：Standard」或「↳ 上游响应：provider_turbo」，并显示「档位不一致」标签

#### Scenario: 已确认未发送档位

- **WHEN** 最终请求未携带 `service_tier`
- **THEN** 首行显示 `Standard`；上游未声明档位或声明 `default` / `standard` 时不显示次行
- **AND** 上游声明 `flex` 时，次行显示「↳ 上游响应：Flex」

#### Scenario: 上游未声明档位

- **WHEN** 最终请求发送 `flex`，上游未声明档位
- **THEN** 只显示 `Flex`

#### Scenario: 没有采集证据

- **WHEN** 查看升级前的记录，或查看未采集 OpenAI 协议档位的记录
- **THEN** 单元格显示 `—`，即使原记录包含结算档位 `service_tier`，也不将其当作出站值

#### Scenario: 管理员关闭再打开新列

- **WHEN** 管理员通过现有列设置隐藏「出站档位」，刷新页面后再打开该列
- **THEN** 隐藏状态在刷新后保留，重新打开时恢复显示在「模型」之后，其他列的设置不变

### Requirement: 档位观测仅随管理用量列表提供

管理用量列表 SHALL 在现有权限内返回可选的 `outbound_service_tier` 和 `upstream_response_service_tier`。出站字段缺失表示没有采集证据，空字符串表示已确认未发送；响应字段缺失表示没有可用的响应声明。普通用户和观察员的用量接口 MUST NOT 返回这两个新字段。

#### Scenario: 有权限的受限管理密钥读取用量

- **WHEN** 有用量列表权限的受限管理密钥读取一条已采集档位的记录
- **THEN** 响应包含该用量行的两项档位观测，不增加关联账号、密钥和用户资源的读取权限

#### Scenario: 观察员或普通用户读取同一记录

- **WHEN** 观察员或普通用户用现有用户侧接口读取属于自己的用量记录，包括列表和详情
- **THEN** 响应不含两项档位观测，页面没有新列，原结算档位 `service_tier` 的返回方式不变

### Requirement: 档位展示不参与结算

系统 MUST 继续按现有计费档位选择和账号、分组配置结算；新增字段及其是否采集成功 MUST NOT 改变结算用的 `service_tier`、费用明细、实际扣款、配额消耗或既有历史记录。

#### Scenario: 普通 OpenAI API Key 仍按现有规则降档

- **WHEN** 没有响应计费例外的 OpenAI API Key 账号请求出站 `priority`、上游显式返回 `default`
- **THEN** 新列显示 Fast 与响应 Standard，现有费用详情、写入的结算档位和实际扣款仍按 Standard 处理

#### Scenario: 已开启响应档位结算的账号继续正常计费

- **WHEN** 启用响应档位结算的账号出站 `default`、上游返回 `ultrafast`
- **THEN** 新列显示 Standard 与响应 Ultrafast；费用仍按原有 Ultrafast 结算规则和适用优惠处理
