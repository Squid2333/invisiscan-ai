# 4.2 移植分类与分割

## Why

4.1 已接通轨迹任务认领，结束后的轨迹可以由 Go worker 安全续做。4.2 移植旧链路的轨迹分类和人体分割，为后续人脸识别与身体 ReID 准备分类结果和人体抠图。

## What Changes

- 分别部署轨迹分类和人体分割两个 Python gRPC 服务。各自锁定最小可运行环境和模型文件，模型在进程启动时加载，单次请求自行携带全部输入。
- 按旧版输入语义从数据库重建轨迹，沿用 `lstm.pth`、归一化参数、标签和短轨迹判定。对进入分类流程的 `indoor`、`outdoor`、`pass` 都执行人体分割。
- 接入 4.1 的 `ended` 处理器。分割图用稳定对象键保存到 A 本地，完成后在有效租约下登记图像和更新轨迹状态。

## Capabilities

### New Capabilities

- `trajectory-classification` — 分类输入语义、旧阈值与分类结果。
- `body-segmentation` — 人体掩码选择、图像序号及产物持久化。

### Modified Capabilities

## Impact

涉及两个独立 Python 环境及 gRPC 入口、Go 后处理 worker、A 本地数据库和图像目录。沿用已有消息字段与数据库表结构，人脸处理、身体 ReID 和云端预览上传由后续阶段接入。[阶段四计划](../../../docs/IMPLEMENTATION_STAGES.md#阶段四轨迹分类与人脸识别)
