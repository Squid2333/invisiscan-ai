"""两个实时算法进程共用的 gRPC 启动及帧校验。"""

import argparse
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import grpc

from invisiscan.v1 import common_pb2


def server_parser(description: str) -> argparse.ArgumentParser:
    """定义两个实时服务共用的监听地址、权重、设备和消息大小参数。"""
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("--listen", required=True, help="TCP 地址或 unix:/path/to/socket")
    parser.add_argument("--weights", type=Path, required=True)
    parser.add_argument("--device", choices=("cpu", "cuda"), default="cuda")
    parser.add_argument("--max-message-bytes", type=int, default=16 << 20)
    return parser


def serve(register, service, args) -> None:
    """注册服务并启动监听，为并行会话设置双向消息上限。"""
    server = grpc.server(
        ThreadPoolExecutor(max_workers=16),
        options=[
            ("grpc.max_receive_message_length", args.max_message_bytes),
            ("grpc.max_send_message_length", args.max_message_bytes),
        ],
    )
    register(service, server)
    server.add_insecure_port(args.listen)
    server.start()
    print(f"gRPC 已监听 {args.listen}", flush=True)
    try:
        server.wait_for_termination()
    except KeyboardInterrupt:
        server.stop(0).wait()


def read_config(requests, context):
    """取出首条配置消息，客户端凭其中的流标识核对握手。"""
    first = next(requests, None)
    if first is None or first.WhichOneof("payload") != "config" or not first.config.stream_id:
        context.abort(grpc.StatusCode.INVALID_ARGUMENT, "首条消息必须包含有效的会话配置")
    return first.config


def read_frame(request, last_seq: int, context):
    """在 gRPC 边界校验帧号、时间戳和紧凑排列的 BGR24 数据。"""
    if request.WhichOneof("payload") != "frame":
        context.abort(grpc.StatusCode.INVALID_ARGUMENT, "配置之后只接受帧")
    frame = request.frame
    if frame.frame_seq <= last_seq or not frame.HasField("frame_time"):
        context.abort(grpc.StatusCode.INVALID_ARGUMENT, "帧号必须递增且包含原始时间戳")
    image = frame.image
    if (
        image.encoding != common_pb2.Image.ENCODING_RAW_BGR24
        or image.width <= 0
        or image.height <= 0
        or len(image.data) != image.width * image.height * 3
    ):
        context.abort(grpc.StatusCode.INVALID_ARGUMENT, "无效的 BGR24 图像")
    return frame
