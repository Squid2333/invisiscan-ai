from __future__ import annotations

import hashlib
from dataclasses import dataclass
from pathlib import Path

import cv2
import numpy as np
import torch
from ultralytics import YOLO


@dataclass(frozen=True)
class PersonDetections:
    boxes: torch.Tensor
    scores: torch.Tensor
    masks: torch.Tensor | None


class PersonDetector:
    def __init__(self, weights: Path, *, device: str = "cuda") -> None:
        self._device = device
        self._yolo = load_yolo(weights)
        model = self._yolo.model
        # 沿用 RGBsort 的模型初始化顺序，保留未融合的模型和原有精度转换。
        model.fuse = lambda *args, **kwargs: model
        model.half().to(device)

    def detect(self, bgr: np.ndarray, *, conf: float = 0.05, iou: float = 0.80) -> PersonDetections:
        """接收缩放后的 BGR 图，返回按模型顺序排列的框、分数和掩码。"""
        # 旧链路先转 RGB，再把 NumPy 数组交给 Ultralytics。
        rgb = cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB)
        result = self._yolo(
            rgb, classes=[0], conf=conf, iou=iou, device=self._device, verbose=False
        )[0]
        return PersonDetections(
            boxes=result.boxes.xyxy,
            scores=result.boxes.conf,
            # 保留模型输出的掩码尺寸，后续按旧逻辑将深度图对齐到这个尺寸。
            masks=result.masks.data if result.masks is not None else None,
        )


def load_yolo(weights: Path) -> YOLO:
    """检测和外观特征共用同一份校验过的权重。"""
    weights = weights.resolve(strict=True)
    manifest = Path(__file__).with_name("weights.sha256")
    expected_hash, _ = manifest.read_text().split()
    digest = hashlib.sha256()
    with weights.open("rb") as file:
        for chunk in iter(lambda: file.read(1024 * 1024), b""):
            digest.update(chunk)
    if digest.hexdigest() != expected_hash:
        raise ValueError(f"权重 SHA-256 不匹配：{weights}")
    return YOLO(str(weights))
