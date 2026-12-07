"""按旧轨迹语义调用 LSTM，每个请求携带完整轨迹。"""

import math
from pathlib import Path

import grpc
import numpy as np

from invisiscan.v1 import perception_pb2, post_track_pb2_grpc
from lstm import load_LSTMmodel, lstm_predict_varlen
from realtime_server import serve, server_parser


def trajectory_lines(request):
    """在内存中恢复旧 TXT 每行的数据口径，深度恢复为旧版四位小数。"""
    return [
        f"{p.x},{p.y},{p.w},{p.h},{p.depth:.4f},{request.frame_height},{request.frame_width}"
        for p in request.points
    ]


class TrajectoryClassificationService(post_track_pb2_grpc.TrajectoryClassificationServiceServicer):
    """模型常驻进程，轨迹及预处理中间状态按请求生成。"""

    def __init__(self, weights: Path, norm: Path, labels: Path, device: str):
        """同时加载模型、归一化参数和训练标签。"""
        self.model = load_LSTMmodel(weights, device=device, labels_path=labels)
        self.model_name = weights.name
        with np.load(norm) as data:
            self.d_p1, self.d_p99 = float(data["d_p1"]), float(data["d_p99"])
        if math.isnan(self.d_p1) or math.isnan(self.d_p99):
            self.d_p1 = self.d_p99 = None

    def ClassifyTrajectory(self, request, context):
        """校验坐标系后按旧规则返回类别、最高概率和各类别概率。"""
        if request.frame_width <= 0 or request.frame_height <= 0:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "画面宽高必须为正")
        threshold = request.confidence_threshold or 0.3
        steps = request.min_steps or 15
        if not 0 < threshold <= 1 or steps <= 0:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "无效的分类阈值或最少步数")
        if any(
            not all(math.isfinite(v) for v in (p.x, p.y, p.w, p.h, p.depth))
            for p in request.points
        ):
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "轨迹点含无效数值")
        lines = trajectory_lines(request)
        category, confidence, probs = lstm_predict_varlen(
            self.model,
            lines,
            confidence_threshold=threshold,
            d_p1=self.d_p1,
            d_p99=self.d_p99,
            xy_is_center=False,
            return_details=True,
            min_steps=steps,
        )
        return perception_pb2.ClassifyTrajectoryResponse(
            category=category,
            confidence=confidence,
            probs=probs,
            steps=len(lines),
            model=self.model_name,
        )


def main():
    """加载文件后再监听。分类服务锁定 CPU 版 Torch。"""
    parser = server_parser("轨迹 LSTM 分类服务")
    parser.set_defaults(device="cpu")
    parser.add_argument("--norm", type=Path, required=True)
    parser.add_argument("--labels", type=Path, required=True)
    args = parser.parse_args()
    if args.device != "cpu":
        parser.error("此服务环境使用 CPU 版 Torch")
    if not args.labels.is_file():
        parser.error("标签文件不存在")
    serve(
        post_track_pb2_grpc.add_TrajectoryClassificationServiceServicer_to_server,
        TrajectoryClassificationService(args.weights, args.norm, args.labels, args.device),
        args,
    )


if __name__ == "__main__":
    main()
