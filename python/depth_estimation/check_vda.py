from __future__ import annotations

import argparse
from pathlib import Path

import numpy as np
import torch

from depth_session import DepthSession, load_vda_weights
from preprocess import prepare_frame


def main() -> None:
    parser = argparse.ArgumentParser(description="校验 VDA 权重并试跑连续帧推理")
    parser.add_argument("weights", type=Path)
    parser.add_argument("--device", choices=("cpu", "cuda"), default="cuda")
    args = parser.parse_args()

    if args.device == "cuda" and not torch.cuda.is_available():
        raise SystemExit("CUDA 不可用")
    state_dict = load_vda_weights(args.weights)

    if args.device == "cuda":
        # 直接运行一次 xformers 算子，同时验证 CUDA 扩展能否实际执行。
        from xformers.ops import memory_efficient_attention

        query = torch.randn(1, 64, 6, 64, dtype=torch.float16, device="cuda")
        attention = memory_efficient_attention(query, query, query)
        if not torch.isfinite(attention).all().item():
            raise SystemExit("xformers CUDA 算子返回了非有限值")

    # 固定种子，模拟 Go 发送的竖屏 BGR24 原图，方便重复验证。
    rng = np.random.default_rng(0)
    height, width = 2560, 1440
    frames = []
    for _ in range(4):
        data = rng.integers(0, 256, size=(height, width, 3), dtype=np.uint8).tobytes()
        frames.append(prepare_frame(data, width, height))
    warm_frame, *inference_frames = frames

    session = DepthSession(state_dict, warm_frame, device=args.device)
    depths = []
    for frame_index, frame in enumerate(inference_frames, start=1):
        depth = session.infer(frame)
        if depth.shape != frame.bgr.shape[:2] or depth.dtype != np.float32 or not np.isfinite(depth).all():
            raise SystemExit(f"第 {frame_index} 帧的深度尺寸或数值错误")
        depths.append(depth)
        print(f"第 {frame_index} 帧：{depth.shape} {depth.dtype}")

    # 模拟重连，用同一张预热图和同一张输入图核对新会话的首帧。
    del session
    restarted = DepthSession(state_dict, warm_frame, device=args.device)
    np.testing.assert_allclose(restarted.infer(inference_frames[0]), depths[0], rtol=1e-5, atol=1e-6)

    print(f"VDA 权重校验通过，{args.device} 连续帧推理和新会话首帧验证通过")


if __name__ == "__main__":
    main()
