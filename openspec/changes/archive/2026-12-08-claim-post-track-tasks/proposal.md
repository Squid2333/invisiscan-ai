# 4.1 接通任务认领

## Why

轨迹结束后已经落库，启动恢复也能查出积压轨迹。目前实时链路还没有 worker 从数据库安全认领任务。阶段四需要先验证并发、崩溃恢复和失败重试，再接入实际算法。

## What Changes

- 用主机 A 本地 PostgreSQL 的 `tracks` 认领字段实现有时限的独占认领。新轨迹和启动恢复只发唤醒通知，worker 以数据库为准。
- 接通按轨迹状态派发的 Go worker，能够从已提交状态继续，并在失败时记录错误、按指数退避重试、达到上限后置为 `failed`。
- 用真实 PostgreSQL 和可控任务处理器验证两个 worker 竞争、租约过期重领、进程重启续做和过期 worker 回写。

## Capabilities

### New Capabilities

- `post-track-task-claiming` — 轨迹结束后任务的认领、续做和失败处理。

### Modified Capabilities

## Impact

涉及 Go 数据层、worker 和实时 pipeline 的任务唤醒入口，沿用两端现有表结构。4.1 用测试处理器验收调度，实际分类、分割、人脸识别和身体 ReID 按各自后续阶段接入。[阶段四计划](../../../docs/IMPLEMENTATION_STAGES.md#阶段四轨迹分类与人脸识别)
