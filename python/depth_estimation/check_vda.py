from __future__ import annotations

import argparse
import hashlib
import sys
from pathlib import Path

import numpy as np
import torch

from preprocess import prepare_frame


def main() -> None:
    parser = argparse.ArgumentParser(description="校验 VDA 权重并试跑连续帧推理")
    parser.add_argument("weights", type=Path)
    parser.add_argument("--device", choices=("cpu", "cuda"), default="cuda")
    args = parser.parse_args()

    project_dir = Path(__file__).resolve().parent
    expected_hash, _ = (project_dir / "weights.sha256").read_text().split()
    with args.weights.open("rb") as weights:
        digest = hashlib.sha256()
        for chunk in iter(lambda: weights.read(1024 * 1024), b""):
            digest.update(chunk)
        if digest.hexdigest() != expected_hash:
            raise SystemExit(f"权重 SHA-256 不匹配：{args.weights}")

        if args.device == "cuda" and not torch.cuda.is_available():
            raise SystemExit("CUDA 不可用")
        weights.seek(0)
        state_dict = torch.load(weights, map_location="cpu", weights_only=True)

    if args.device == "cuda":
        from xformers.ops import memory_efficient_attention

        query = torch.randn(1, 64, 6, 64, dtype=torch.float16, device="cuda")
        attention = memory_efficient_attention(query, query, query)
        if not torch.isfinite(attention).all().item():
            raise SystemExit("xformers CUDA 算子返回了非有限值")

    # 此处复用旧实现验证依赖和权重，服务接入时再移植模型代码。
    sys.path.insert(0, str(project_dir.parents[1] / "legacy" / "RGBDSort"))
    from video_depth_anything.video_depth_stream import VideoDepthAnything

    if args.device == "cpu":
        # 旧时序模块按 xformers 是否已安装分支，CPU 试跑走已有的 PyTorch 路径。
        from video_depth_anything.motion_module import motion_module

        motion_module.XFORMERS_AVAILABLE = False

    model = VideoDepthAnything(
        encoder="vits", features=64, out_channels=[48, 96, 192, 384]
    )
    model.load_state_dict(state_dict)
    model = model.to(args.device).eval()

    rng = np.random.default_rng(0)
    height, width = 2560, 1440
    for frame_index in range(3):
        data = rng.integers(0, 256, size=(height, width, 3), dtype=np.uint8).tobytes()
        frame = prepare_frame(data, width, height)
        depth = model.infer_video_depth_one(
            frame.rgb, input_size=384, device=args.device, fp32=args.device == "cpu"
        )
        if depth.shape != frame.bgr.shape[:2] or not np.isfinite(depth).all():
            raise SystemExit(f"第 {frame_index + 1} 帧的深度尺寸或数值错误")
        print(f"第 {frame_index + 1} 帧：{depth.shape} {depth.dtype}")

    print(f"VDA 权重校验通过，{args.device} 连续帧推理通过")


if __name__ == "__main__":
    main()
