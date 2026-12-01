from __future__ import annotations

import hashlib
from pathlib import Path

import numpy as np
import torch

from preprocess import PreparedFrame
from video_depth_anything.motion_module.motion_module import TemporalAttention
from video_depth_anything.video_depth_stream import VideoDepthAnything


def load_vda_weights(path: Path) -> dict[str, torch.Tensor]:
    """校验权重文件，将参数读到 CPU，供多个会话初始化时复用。"""
    manifest = Path(__file__).with_name("weights.sha256")
    expected_hash, _ = manifest.read_text().split()
    with path.open("rb") as weights:
        digest = hashlib.sha256()
        for chunk in iter(lambda: weights.read(1024 * 1024), b""):
            digest.update(chunk)
        if digest.hexdigest() != expected_hash:
            raise ValueError(f"权重 SHA-256 不匹配：{path}")
        weights.seek(0)
        return torch.load(weights, map_location="cpu", weights_only=True)


class DepthSession:
    """每条流创建一个实例，重连时由新实例重新建立时序窗口。"""

    def __init__(
        self,
        state_dict: dict[str, torch.Tensor],
        warm_frame: PreparedFrame,
        *,
        device: str = "cuda",
        input_size: int = 384,
    ) -> None:
        self._device = device
        self._input_size = input_size
        self._frame_shape = warm_frame.rgb.shape
        self._model = VideoDepthAnything(
            encoder="vits", features=64, out_channels=[48, 96, 192, 384]
        )
        self._model.load_state_dict(state_dict)
        self._model.to(device).eval()
        if device == "cpu":
            # xformers 的时序 attention 只支持 GPU，CPU 试跑用已有的 PyTorch 路径。
            for module in self._model.modules():
                if isinstance(module, TemporalAttention):
                    module._use_memory_efficient_attention_xformers = False

        # 沿用 RGBsort，用同一张图连续预热两次。预热只填充缓存，深度图丢弃。
        for _ in range(2):
            self.infer(warm_frame)

    def infer(self, frame: PreparedFrame) -> np.ndarray:
        """更新时序窗口，返回与推理图对齐的 float32 相对深度图。"""
        # 缓存张量按预热帧的尺寸建立，尺寸变化后需要重新初始化。
        if frame.rgb.shape != self._frame_shape:
            raise ValueError("推理图尺寸已变化，需要重建深度会话")
        return self._model.infer_video_depth_one(
            frame.rgb,
            input_size=self._input_size,
            device=self._device,
            fp32=self._device == "cpu",
        )
