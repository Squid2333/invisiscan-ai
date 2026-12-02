"""检测流逐帧输出深度过滤后的检测框、ReID 特征和 GMC 矩阵。"""

from pathlib import Path
from threading import Lock
from time import perf_counter
from typing import Callable

import grpc
import numpy as np

from depth_filter import DepthFilter, DepthFilterConfig, FilteredDetections
from detector import PersonDetections, PersonDetector
from gmc import SparseOptFlowGMC
from invisiscan.v1 import common_pb2, perception_pb2, realtime_pb2, realtime_pb2_grpc
from realtime_server import read_config, read_frame, serve, server_parser
from reid import ReIDEncoder


class PersonDetectionService(realtime_pb2_grpc.PersonDetectionServiceServicer):
    def __init__(
        self, weights: Path, device: str, *,
        observe: Callable[[int, PersonDetections, FilteredDetections], None] | None = None,
    ) -> None:
        """启动时加载检测和 ReID 预测器，供各条流共享。"""
        self._detector = PersonDetector(weights, device=device)
        self._reid = ReIDEncoder(weights, device=device)
        self._name = weights.name
        self._observe = observe
        # Ultralytics 的预测器跨调用复用可变状态，串行访问两套预测器。
        self._predictor_lock = Lock()

    def DetectPeople(self, request_iterator, context):
        """为当前流维护 ROI 和光流历史，并按帧输出检测、ReID 与 GMC 结果。"""
        config = read_config(request_iterator, context)
        default_roi = DepthFilterConfig().roi
        selection = config.WhichOneof("roi_selection")
        # 区分使用旧默认 ROI、指定原图坐标和关闭 ROI 三种情况。
        if selection is None:
            config.roi.CopyFrom(common_pb2.BBox(
                x1=default_roi[0], y1=default_roi[1], x2=default_roi[2], y2=default_roi[3]
            ))
        roi = None
        if config.HasField("roi"):
            roi = config.roi.x1, config.roi.y1, config.roi.x2, config.roi.y2
            if not (np.isfinite(roi).all() and roi[0] < roi[2] and roi[1] < roi[3]):
                context.abort(grpc.StatusCode.INVALID_ARGUMENT, "ROI 必须是有效的原图像素矩形")
        elif not config.disable_roi:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "disable_roi 必须为 true")
        depth_filter = DepthFilter(DepthFilterConfig(roi=roi))
        gmc = SparseOptFlowGMC()
        yield realtime_pb2.DetectPeopleResponse(ready=realtime_pb2.PersonDetectionStreamReady(
            config=config, model=self._name, reid_dim=self._reid.dimension,
        ))

        last_seq = 0
        for request in request_iterator:
            start = perf_counter()
            frame = read_frame(request, last_seq, context)
            last_seq = frame.frame_seq
            width, height = frame.image.width, frame.image.height
            if (
                frame.warmed_up or len(frame.depth_f32le) != width * height * 4
                or not np.isfinite((frame.scale_w, frame.scale_h)).all()
                or min(frame.scale_w, frame.scale_h) <= 0
            ):
                context.abort(grpc.StatusCode.INVALID_ARGUMENT, "深度数据或缩放比例无效")
            bgr = np.frombuffer(frame.image.data, dtype=np.uint8).reshape(height, width, 3)
            # protobuf 的 bytes 只读，复制后让 PyTorch 使用可写的深度数组。
            depth = np.frombuffer(frame.depth_f32le, dtype="<f4").reshape(height, width).copy()
            with self._predictor_lock:
                candidates = self._detector.detect(bgr)
            detected_at = perf_counter()
            selected = depth_filter.apply(candidates, depth, scale_w=frame.scale_w, scale_h=frame.scale_h)
            # 离线回放用原始候选定位差异，常规实时启动沿用默认空值。
            if self._observe is not None:
                self._observe(last_seq, candidates, selected)
            filtered_at = perf_counter()
            with self._predictor_lock:
                features = self._reid.extract(bgr, selected)
            reid_at = perf_counter()
            warp = gmc.apply(bgr)
            result = perception_pb2.FrameResult(
                frame_seq=last_seq, frame_time=frame.frame_time,
                infer_width=width, infer_height=height, gmc_warp=warp.ravel(),
                depth_gate=selected.depth_gate, roi_depth_valid=selected.roi_depth_valid,
            )
            boxes = selected.boxes.cpu().tolist()
            scores = selected.scores.cpu().tolist()
            depths = selected.depths.cpu().tolist()
            for box, score, value, feature in zip(boxes, scores, depths, features, strict=True):
                detection = result.detections.add(
                    box=common_pb2.BBox(x1=box[0], y1=box[1], x2=box[2], y2=box[3]),
                    score=score, depth=value,
                )
                if feature is not None:
                    detection.reid_feature.extend(feature.tolist())
            finished = perf_counter()
            result.timings.total_ms = (finished - start) * 1000
            result.timings.stages_ms.update({
                "detect": (detected_at - start) * 1000,
                "filter": (filtered_at - detected_at) * 1000,
                "reid": (reid_at - filtered_at) * 1000,
                "gmc_and_result": (finished - reid_at) * 1000,
            })
            yield realtime_pb2.DetectPeopleResponse(result=result)


if __name__ == "__main__":
    args = server_parser("逐帧人体检测服务").parse_args()
    serve(
        realtime_pb2_grpc.add_PersonDetectionServiceServicer_to_server,
        PersonDetectionService(args.weights, args.device), args,
    )
