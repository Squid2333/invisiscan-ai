## Why

阶段计划的 3.5 要验证实时 pipeline 在跟踪途中退出后能恢复，以及跟踪、裁剪和写库引入了多少开销。3.4 已跑通受控正样本，已有 PostgreSQL 崩溃测试覆盖阶段一的 mock 路径。

## What Changes

- 用实时跟踪中的进程中止和重启验证相机锁与恢复范围。
- 记录 BGR 传输、解码、跟踪、裁剪和写库的耗时，注明测试输入和样本数。

## Capabilities

### New Capabilities

- `realtime-recovery` — 在 OpenSpec 中登记实时恢复和资源验收的行为。

### Modified Capabilities

## Impact

涉及 Go pipeline、采集和 PostgreSQL 恢复路径的集成测试与耗时统计。阶段范围见 [3.5 阶段计划](../../../../docs/IMPLEMENTATION_STAGES.md#阶段三go-botsort-与事件轨迹回归)。
