"""移植旧 BoT-SORT 的 sparseOptFlow 全局运动补偿。

每条检测流创建一个实例，在推理尺寸的 BGR 图上估算从上一帧到当前帧的
2×3 仿射矩阵。Go 在关联人体框之前，用矩阵修正预测的轨迹位置。
旧版用整帧提取光流点。首帧、匹配点不足或 OpenCV 估计失败时返回单位矩阵。
"""

from __future__ import annotations

import cv2
import numpy as np


class SparseOptFlowGMC:
    def __init__(self) -> None:
        self._previous_frame: np.ndarray | None = None
        self._previous_points: np.ndarray | None = None

    def apply(self, bgr: np.ndarray) -> np.ndarray:
        warp = np.eye(2, 3)
        height, width = bgr.shape[:2]
        try:
            gray = cv2.cvtColor(bgr, cv2.COLOR_BGR2GRAY)
            # 沿用旧版默认的 2 倍降采样和角点参数。
            gray = cv2.resize(gray, (width // 2, height // 2))
            points = cv2.goodFeaturesToTrack(
                gray, maxCorners=1000, qualityLevel=0.01, minDistance=1,
                mask=None, blockSize=3, useHarrisDetector=False, k=0.04,
            )

            if self._previous_points is not None:
                matched, status, _ = cv2.calcOpticalFlowPyrLK(
                    self._previous_frame, gray, self._previous_points, None
                )
                if matched is None or status is None:
                    return warp
                valid = status.ravel() != 0
                if np.count_nonzero(valid) > 4:
                    estimate, _ = cv2.estimateAffinePartial2D(
                        self._previous_points[valid], matched[valid], method=cv2.RANSAC
                    )
                    if estimate is None:
                        return warp
                    warp = estimate
                    # 只有平移量需要换回输入图的像素单位。
                    warp[:, 2] *= 2
        except cv2.error:
            # 旧跟踪器在 OpenCV 抛错时回退，上一张可用帧仍留在状态里。
            return warp

        # 即使匹配点不足，旧链路也会用当前帧的角点继续估计下一帧。
        self._previous_frame = gray
        self._previous_points = points
        return warp
