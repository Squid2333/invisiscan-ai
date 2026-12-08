# 4.3 拆分人脸服务与底库计算

## Why

4.2 已能产出人体分割图。4.3 把旧人脸推理拆成可独立替换的服务，并预先计算底库模板特征，为下一步识别判定提供固定模型下的输入。

## What Changes

- 新增独立的 MTCNN 对齐、FaceXFormer + DSL-FIQA 质量评分和 AdaFace 特征服务，分别锁定依赖与权重。
- 在 A 上轮询新模板和待重试模板，把特征按模板和模型标识写入 `face_embeddings`。更换模型时先补齐新模型特征，再按后续识别流程切换。
- 按数据模型提供旧 MySQL `pictures` 迁移脚本，验证重复导入和旧版特征一致性。

## Capabilities

### New Capabilities

- `face-inference-services` — 人脸对齐、质量评分和特征推理。
- `face-template-embeddings` — 模板特征计算、模型切换准备和旧底库导入。

### Modified Capabilities

## Impact

涉及 Python 服务、gRPC 契约、A 的模板轮询、云端模板对象读取和旧库迁移。4.4 接入身份打分与自动登记，4.5 验证旧识别轨迹的完整判定。[阶段四计划](../../../docs/IMPLEMENTATION_STAGES.md#阶段四轨迹分类与人脸识别)
