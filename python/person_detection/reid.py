from __future__ import annotations

from pathlib import Path

import numpy as np
import torch
from ultralytics.utils.ops import xywh2xyxy, xyxy2xywh
from ultralytics.utils.plotting import save_one_box

from depth_filter import FilteredDetections
from detector import load_yolo


class ReIDEncoder:
    def __init__(self, weights: Path, *, device: str = "cuda") -> None:
        # 旧 BoT-SORT 单独加载检测权重，保留外观模型自己的融合和精度设置。
        self._model = load_yolo(weights)
        layer = len(self._model.model.model) - 2
        # 用合成图初始化预测器并测出维度，启动时无需读取示例图片。
        features = self._model(
            np.zeros((640, 640, 3), dtype=np.uint8),
            embed=[layer],
            device=device,
            verbose=False,
            save=False,
        )
        self.dimension = features[0].numel()

    def extract(
        self,
        bgr: np.ndarray,
        detections: FilteredDetections,
        *,
        track_high_thresh: float = 0.1,
        track_low_thresh: float = 0.1,
    ) -> list[np.ndarray | None]:
        """按过滤后的框顺序返回未归一化特征，未参与跟踪的框对应 None。"""
        scores = detections.scores.detach().cpu().numpy().astype(np.float32)
        high = scores >= track_high_thresh
        low = (scores > track_low_thresh) & (scores < track_high_thresh)
        features: list[np.ndarray | None] = [None] * len(scores)

        # BoT-SORT 将高分组和第二轮关联组分开交给预测器。
        for group in (high, low):
            indices = np.flatnonzero(group)
            if not len(indices):
                continue
            boxes = detections.boxes[group].detach().cpu().numpy().astype(np.float32)
            # 旧版先生成 float32 的中心坐标，拼接整型索引后升为 float64 再转回角点。
            xywh = xyxy2xywh(boxes).astype(np.float64)
            corners = xywh2xyxy(torch.from_numpy(xywh))
            # 复用旧版的裁剪扩边、整型取值及颜色顺序。
            crops = [save_one_box(box, bgr, save=False) for box in corners]
            for index, feature in zip(indices, self._model.predictor(crops), strict=True):
                features[index] = feature.cpu().numpy()
        return features
