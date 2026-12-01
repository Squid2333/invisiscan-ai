from __future__ import annotations

from dataclasses import dataclass
from typing import Literal

import numpy as np
import torch
from torch.nn import functional as F

from detector import PersonDetections


@dataclass(frozen=True)
class DepthFilterConfig:
    # 默认值来自 legacy/RGBDSort/RGBsort.py。ROI 使用原图像素坐标。
    roi: tuple[int, int, int, int] | None = (800, 1000, 1200, 1100)
    roi_percentile: float = 50.0
    default_depth_threshold: float = 2.5
    gate_offset: float = 0.4
    mode: Literal["ge", "le", "off"] = "ge"
    nms_iou_close: float = 0.3
    nms_iou_far: float = 0.6
    nms_depth_delta: float = 0.7


@dataclass(frozen=True)
class FilteredDetections:
    boxes: torch.Tensor
    scores: torch.Tensor
    depths: torch.Tensor
    indices: torch.Tensor
    candidate_depths: torch.Tensor
    depth_gate: float
    roi_depth_valid: bool


class DepthFilter:
    """每条检测流创建一个实例，用于保留该流上次有效的 ROI 深度。"""

    def __init__(self, config: DepthFilterConfig = DepthFilterConfig()) -> None:
        self._config = config
        self._last_roi_depth: float | None = None

    def apply(
        self,
        detections: PersonDetections,
        depth: np.ndarray,
        *,
        scale_w: float,
        scale_h: float,
    ) -> FilteredDetections:
        """用同帧深度图处理检测结果，保留原候选索引供后续步骤对齐。"""
        config = self._config
        roi_depth_valid = self._update_roi_depth(depth, scale_w, scale_h)
        base = self._last_roi_depth
        if base is None:
            base = config.default_depth_threshold
        depth_gate = base + config.gate_offset

        boxes, scores = detections.boxes, detections.scores
        depths = boxes.new_empty((0,), dtype=torch.float32)
        if len(boxes):
            depth_tensor = torch.as_tensor(depth, dtype=torch.float32, device=boxes.device)
            depths = _candidate_depths(detections, depth_tensor)
        indices = torch.arange(len(boxes), device=boxes.device)
        if config.mode != "off":
            meets_gate = depths >= depth_gate if config.mode == "ge" else depths <= depth_gate
            # 深度缺失时沿用旧链路，保留候选给 NMS。
            indices = indices[~torch.isfinite(depths) | meets_gate]

        indices = indices[_depth_aware_nms(boxes[indices], scores[indices], depths[indices], config)]
        return FilteredDetections(
            boxes=boxes[indices],
            scores=scores[indices],
            depths=depths[indices],
            indices=indices,
            candidate_depths=depths,
            depth_gate=depth_gate,
            roi_depth_valid=roi_depth_valid,
        )

    def _update_roi_depth(self, depth: np.ndarray, scale_w: float, scale_h: float) -> bool:
        roi = self._config.roi
        if roi is None:
            return False
        left, top, right, bottom = roi
        height, width = depth.shape
        # 旧链路先按横纵比例映射并截断，再分别裁剪左上角和右下角。
        roi_patch = depth[
            max(0, min(int(top / scale_h), height - 1)) : max(0, min(int(bottom / scale_h), height)),
            max(0, min(int(left / scale_w), width - 1)) : max(0, min(int(right / scale_w), width)),
        ]
        finite = roi_patch[np.isfinite(roi_patch)]
        if not finite.size:
            return False
        self._last_roi_depth = float(np.percentile(finite, self._config.roi_percentile))
        return True


def _candidate_depths(detections: PersonDetections, depth: torch.Tensor) -> torch.Tensor:
    depths = depth.new_full((len(detections.boxes),), float("nan"))
    masks = detections.masks
    if masks is not None and masks.numel():
        if masks.ndim == 4:
            masks = masks.squeeze(1)
        # 掩码仍在 YOLO 的输出坐标系，沿用旧版插值方式对齐深度图。
        resized = F.interpolate(
            depth[None, None], size=masks.shape[-2:], mode="bilinear", align_corners=False
        )[0, 0]
        for index, mask in enumerate(masks.to(device=depth.device, dtype=torch.bool)):
            depths[index] = _iqr_median(resized[mask])
        return depths

    height, width = depth.shape
    for index, box in enumerate(detections.boxes):
        left, top, right, bottom = map(int, box.tolist())
        patch = depth[
            max(0, min(top, height - 1)) : max(0, min(bottom, height)),
            max(0, min(left, width - 1)) : max(0, min(right, width)),
        ]
        depths[index] = _iqr_median(patch.reshape(-1))
    return depths


def _iqr_median(values: torch.Tensor) -> torch.Tensor | float:
    values = values[torch.isfinite(values)]
    if not values.numel():
        return float("nan")
    # 旧链路超过 4096 点时有放回抽样，保持同设备、同随机种子下的行为。
    if values.numel() > 4096:
        values = values[torch.randint(values.numel(), (4096,), device=values.device)]
    if values.numel() > 1:
        q1 = torch.quantile(values, 0.25)
        q3 = torch.quantile(values, 0.75)
        iqr = q3 - q1
        if iqr > 0:
            inliers = values[(values >= q1 - 1.5 * iqr) & (values <= q3 + 1.5 * iqr)]
            if inliers.numel():
                values = inliers
    return values.median()


def _depth_aware_nms(
    boxes: torch.Tensor, scores: torch.Tensor, depths: torch.Tensor, config: DepthFilterConfig
) -> torch.Tensor:
    order = scores.argsort(descending=True)
    sorted_boxes, sorted_depths = boxes[order], depths[order]
    suppressed = torch.zeros(len(order), dtype=torch.bool, device=boxes.device)
    kept = []
    for i, (box, depth) in enumerate(zip(sorted_boxes, sorted_depths)):
        if suppressed[i]:
            continue
        kept.append(i)
        for j in range(i + 1, len(order)):
            if suppressed[j]:
                continue
            other_depth = sorted_depths[j]
            threshold = config.nms_iou_close
            if torch.isfinite(depth) and torch.isfinite(other_depth):
                if torch.abs(depth - other_depth) >= config.nms_depth_delta:
                    threshold = config.nms_iou_far
            if _iou(box, sorted_boxes[j]) > threshold:
                suppressed[j] = True
    return order[torch.tensor(kept, dtype=torch.long, device=boxes.device)]


def _iou(box: torch.Tensor, other: torch.Tensor) -> torch.Tensor:
    overlap = (torch.minimum(box[2:], other[2:]) - torch.maximum(box[:2], other[:2])).clamp(min=0)
    intersection = overlap[0] * overlap[1]
    size = (box[2:] - box[:2]).clamp(min=0)
    other_size = (other[2:] - other[:2]).clamp(min=0)
    return intersection / (size[0] * size[1] + other_size[0] * other_size[1] - intersection + 1e-6)
