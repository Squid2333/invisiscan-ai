from __future__ import annotations

from dataclasses import dataclass

import cv2
import numpy as np


@dataclass(frozen=True)
class PreparedFrame:
    bgr: np.ndarray
    rgb: np.ndarray
    # 推理坐标分别乘以这两个比例，得到原图坐标。
    scale_w: float
    scale_h: float


def prepare_frame(data: bytes, width: int, height: int, max_side: int = 960) -> PreparedFrame:
    if width <= 0 or height <= 0 or len(data) != width * height * 3:
        raise ValueError("BGR24 帧的宽高与字节数不匹配")

    bgr = np.frombuffer(data, dtype=np.uint8).reshape(height, width, 3)
    long_side = max(width, height)
    if max_side > 0 and long_side > max_side:
        scale = max_side / long_side
        # 旧链路用 int 截断，两个坐标比例要按缩放后的整数尺寸分别计算。
        bgr = cv2.resize(
            bgr,
            (int(width * scale), int(height * scale)),
            interpolation=cv2.INTER_LINEAR,
        )

    infer_height, infer_width = bgr.shape[:2]
    return PreparedFrame(
        bgr=bgr,
        rgb=cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB),
        scale_w=width / infer_width,
        scale_h=height / infer_height,
    )
