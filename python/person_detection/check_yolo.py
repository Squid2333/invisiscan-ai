from __future__ import annotations

import argparse
from pathlib import Path

import cv2
import numpy as np
import torch
from ultralytics.utils import ASSETS

from detector import PersonDetector


def main() -> None:
    parser = argparse.ArgumentParser(description="校验 YOLO26m-seg 权重并试跑空画面和多人画面")
    parser.add_argument("weights", type=Path)
    parser.add_argument("--device", choices=("cpu", "cuda"), default="cuda")
    args = parser.parse_args()

    if args.device == "cuda" and not torch.cuda.is_available():
        raise SystemExit("CUDA 不可用")
    detector = PersonDetector(args.weights, device=args.device)

    frame = cv2.imread(str(ASSETS / "bus.jpg"))
    # 使用固定尺寸模拟旧链路默认长边缩放的结果。
    frame = cv2.resize(frame, (720, 960), interpolation=cv2.INTER_LINEAR)
    for name, image in (("空画面", np.zeros_like(frame)), ("多人画面", frame)):
        detections = detector.detect(image)
        count = len(detections.boxes)
        if detections.boxes.shape != (count, 4) or detections.scores.shape != (count,):
            raise SystemExit(f"{name}的框与分数数量不匹配")
        if not torch.isfinite(detections.boxes).all() or not torch.isfinite(detections.scores).all():
            raise SystemExit(f"{name}的框或分数含非有限值")
        if detections.masks is not None and len(detections.masks) != count:
            raise SystemExit(f"{name}的框与掩码数量不匹配")
        if name == "空画面" and count:
            raise SystemExit("空画面意外出现人体候选框")
        if name == "多人画面" and (count < 2 or detections.masks is None):
            raise SystemExit("多人画面缺少人体框或实例掩码")
        mask_shape = tuple(detections.masks.shape) if detections.masks is not None else None
        print(f"{name}：{count} 个框，掩码尺寸 {mask_shape}")

    print(f"YOLO26m-seg 权重校验通过，{args.device} 试跑通过")


if __name__ == "__main__":
    main()
