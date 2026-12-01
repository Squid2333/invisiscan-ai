"""深度流在每次 RPC 内维护一个 VDA 会话，首帧只用于两次预热。"""

from pathlib import Path
from time import perf_counter

import numpy as np

from depth_session import DepthSession, load_vda_weights
from invisiscan.v1 import common_pb2, realtime_pb2, realtime_pb2_grpc
from preprocess import prepare_frame
from realtime_server import read_config, read_frame, serve, server_parser


class DepthService(realtime_pb2_grpc.DepthServiceServicer):
    def __init__(self, weights: Path, device: str) -> None:
        """启动时校验并读取共享权重，各条流据此创建独立模型实例。"""
        self._weights = load_vda_weights(weights)
        self._name = weights.name
        self._device = device

    def EstimateDepth(self, request_iterator, context):
        """首帧用于两次预热，随后逐帧回传推理图和对齐的相对深度。"""
        config = read_config(request_iterator, context)
        config.max_side = config.max_side or 960
        config.depth_input_size = config.depth_input_size or 384
        yield realtime_pb2.EstimateDepthResponse(
            ready=realtime_pb2.DepthStreamReady(config=config, model=self._name)
        )
        session = None
        last_seq = 0
        for request in request_iterator:
            start = perf_counter()
            frame = read_frame(request, last_seq, context)
            last_seq = frame.frame_seq
            image = frame.image
            prepared = prepare_frame(image.data, image.width, image.height, config.max_side)
            prepared_at = perf_counter()
            result = realtime_pb2.DepthFrameResult(frame_seq=last_seq, frame_time=frame.frame_time)
            if session is None:
                session = DepthSession(
                    self._weights, prepared, device=self._device, input_size=config.depth_input_size
                )
                result.warmed_up = True
            else:
                depth = session.infer(prepared)
                result.image.CopyFrom(common_pb2.Image(
                    encoding=common_pb2.Image.ENCODING_RAW_BGR24,
                    data=prepared.bgr.tobytes(),
                    width=prepared.bgr.shape[1],
                    height=prepared.bgr.shape[0],
                ))
                # 统一为小端 float32，检测服务借助图像宽高恢复深度图形状。
                result.depth_f32le = depth.astype(np.dtype("<f4"), copy=False).tobytes()
                result.scale_w, result.scale_h = prepared.scale_w, prepared.scale_h
            finished = perf_counter()
            result.timings.total_ms = (finished - start) * 1000
            result.timings.stages_ms["prepare"] = (prepared_at - start) * 1000
            result.timings.stages_ms["depth"] = (finished - prepared_at) * 1000
            yield realtime_pb2.EstimateDepthResponse(result=result)


if __name__ == "__main__":
    args = server_parser("流式 VDA 深度服务").parse_args()
    serve(realtime_pb2_grpc.add_DepthServiceServicer_to_server, DepthService(args.weights, args.device), args)
