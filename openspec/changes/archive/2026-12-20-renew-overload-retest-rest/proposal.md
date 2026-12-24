# Proposal

## Why

质量规则复测仍为 `overload` 时会沿用已排时间，配置的过载静置只在首次关闭调度时生效。持续过载需要与持续降智一样，在每次确认结果后按配置重新计算静置。

## What Changes

- `overload_retest_minutes` 接受 `0` 至 `10080` 的整数分钟。显式 `0` 按 Cron 排程，缺省值为 `10` 分钟。
- 复测仍为 `overload` 且静置为正数时，从本轮判定重新计算静置到期时间，下次定时检测取已排检测时间和新到期时间中的较晚者。
- 首次因过载关闭调度且静置为正数时，首轮复测排在静置到期时间。管理端表单同步提供取值范围和复测说明。

## Capabilities

### New Capabilities

- `account-quality-retest-scheduling`: 账号质量规则关闭调度后的过载静置与复测排程。

### Modified Capabilities

## Impact

- 影响账号质量规则的下次检测时间，以及静置期内的检测触发。
- 影响 `overload_retest_minutes` 的 API 校验、管理端表单及规则模板和批量复用入口。
