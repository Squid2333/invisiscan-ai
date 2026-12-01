# 人体检测推理环境

`PersonDetectionService` 的检测模块使用 Linux x86-64、Python 3.10、Ultralytics 8.4.37 和 CUDA 12.1 的 PyTorch wheel。`uv.lock` 由 uv 0.8.15 生成。OpenCV 使用 Ultralytics 声明的 `opencv-python`，NumPy 和 OpenCV 版本与本地旧链路复测环境一致。 [Ultralytics 8.4.37 依赖](https://github.com/ultralytics/ultralytics/blob/v8.4.37/pyproject.toml#L56-L71)

在仓库根目录运行以下命令。权重路径可以替换为部署时的外部挂载路径。启动时检查 `weights.sha256`，用空画面和 Ultralytics 自带的 `bus.jpg` 验证人体框、分数与实例掩码的对应关系。加 `--device cpu` 可在 CPU 上运行。

```bash
YOLO_AUTOINSTALL=false uv run --project python/person_detection --locked --no-dev \
  python python/person_detection/check_yolo.py legacy/RGBDSort/weights/yolo26m-seg.pt
```

`PersonDetector.detect` 接收已经缩放的 BGR 图，按旧链路先转 RGB，再交给 Ultralytics。默认参数为人体类别 `0`、`conf=0.05`、`iou=0.80`。检测框使用缩放后的图像坐标。掩码保留模型输出尺寸和顺序，后续深度过滤会将深度图对齐到该尺寸。

每条检测流创建一个 `DepthFilter`。`DepthFilterConfig(roi=(x1, y1, x2, y2))` 用原图像素坐标配置 ROI，默认 `(800, 1000, 1200, 1100)`。`roi=None` 关闭 ROI，使用默认门限 `2.9`。将 `PersonDetector.detect` 的结果、同帧 VDA 深度图和预处理的 `scale_w`、`scale_h` 交给 `DepthFilter.apply`。过滤结果带原候选索引，本帧门限和 ROI 是否有效。更换 ROI 或重连时创建新实例，从空的 ROI 历史开始。Go 侧传入相机配置安排在 2.4.8。

`ReIDEncoder` 另行加载同一份校验过的 YOLO26m-seg 权重，将过滤后的框按 BoT-SORT 的规则分组、裁剪，取倒数第二层的 512 维未归一化特征。默认只处理分数至少为 `0.1` 的框，输出列表与过滤后的框顺序一致，其余位置为 `None`。

每条检测流用一个 `SparseOptFlowGMC`。每帧传入推理尺寸的 BGR 图，返回从上一帧映射到当前帧的 2×3 矩阵，平移量以推理图像素计。沿用旧 `sparseOptFlow` 对整帧取角点，空检测帧也参与估计。Go 在跟踪关联前应用矩阵。 [旧光流实现](https://github.com/ultralytics/ultralytics/blob/v8.4.37/ultralytics/trackers/utils/gmc.py#L241-L299)

在仓库根目录运行深度过滤、ReID 和 GMC 测试。

```bash
uv run --project python/person_detection --locked --no-dev python -m unittest discover -s python/person_detection -v
```
