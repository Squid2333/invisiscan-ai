# face-inference-services Specification

## Purpose

让人脸对齐、质量评估和向量提取可以独立部署及替换，同时保留旧链路的图像预处理、结果顺序和特征数值口径，供轨迹识别和底库计算共用。

## Requirements

### Requirement: MTCNN 对齐

`FaceAlignmentService.AlignFaces` MUST 沿用旧版单图最多选一张脸的规则，逐项返回对齐结果，成功图为 112×112 RGB 人脸图，默认编码为 JPEG。

#### Scenario: 批次混有人脸与无人脸

- **WHEN** 一批有效图像中既有人脸也有无人脸样本
- **THEN** 结果数量和顺序与输入一致，无人脸位置回报 `found=false`

#### Scenario: 底库计算请求无损对齐图

- **WHEN** 调用方将 `AlignFacesRequest.lossless` 设为 `true`
- **THEN** 成功图编码为无损 PNG，解码像素与 MTCNN 对齐输出一致

### Requirement: 人脸质量评估

`FaceQualityService.AssessQuality` MUST 从请求携带的原始裁剪图检测人脸和 FaceXFormer 关键点。评分沿用旧版的 `512×512` 对齐图和 DSL-FIQA 流程。返回的 `realigned` MUST 使用同一组关键点，从原始像素直接按 AdaFace 的五点模板对齐为 `112×112` JPEG。

#### Scenario: 原始裁剪图用于二轮特征

- **WHEN** 单张原始裁剪图成功对齐并完成评分
- **THEN** `quality` 来自 `512×512` 评分图，`realigned` 可直接传入 `EmbedFaces`，生成时不经过 `512×512` 评分图

#### Scenario: 部分输入未能重新对齐

- **WHEN** 批次中只有部分图片能够重新对齐
- **THEN** 服务返回这些图片的原输入索引、重对齐图和原始质量分，按分数从高到低排列

### Requirement: AdaFace 特征提取

`FaceEmbeddingService.EmbedFaces` MUST 对符合契约的对齐图输出 AdaFace ir_50 的 512 维单位向量、归一化前范数和模型标识。

#### Scenario: 特征批次有单张解码失败

- **WHEN** 一批对齐图中有一张无法解码
- **THEN** 对应位置返回 `ok=false`，其余有效结果保留原顺序

### Requirement: 独立调用与部署

三项推理 MUST 各自提供独立端点、可复现的运行环境和权重版本。模型可常驻，调用所需的图像随请求提供。

#### Scenario: 单独部署或重启一个服务

- **WHEN** 该服务就绪后收到完整请求
- **THEN** 它可以独立返回结果，无需建立前序 RPC 会话
