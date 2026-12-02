"""将同一录像在旧链路和两条真实 gRPC 流之间逐帧对照。"""

import argparse
from concurrent.futures import ThreadPoolExecutor
from hashlib import sha256
import json
import math
import os
from pathlib import Path
from queue import Queue
import sys
from tempfile import TemporaryDirectory

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT / "python" / path) for path in ("gen", "depth_estimation", "person_detection", "")]

import cv2
import grpc
import numpy as np
import torch
import ultralytics
from google.protobuf.timestamp_pb2 import Timestamp

from depth_estimation.server import DepthService
from invisiscan.v1 import common_pb2 as common, perception_pb2 as perception, realtime_pb2 as pb
from invisiscan.v1 import realtime_pb2_grpc as rpc
from person_detection.server import PersonDetectionService
from perception_reference import LegacyReference

# 按数据产生的先后顺序报告第一处差异。整数、像素和掩码要求完全一致。
TOLERANCES = {
    "warmup": 0, "bgr": 0, "depth": 1e-4, "boxes": 1e-4, "scores": 1e-6, "masks": 0,
    "roi_valid": 0, "gate": 1e-4, "candidate_depths": 1e-4, "kept_indices": 0,
    "kept_boxes": 1e-4, "kept_scores": 1e-6, "kept_depths": 1e-4, "reid": 1e-5, "gmc": 1e-6,
}
ARRAYS = ("bgr", "depth", "masks")
OPTIONS = (("grpc.max_receive_message_length", 16 << 20), ("grpc.max_send_message_length", 16 << 20))


class Stream:
    """保持每条流同一时刻只有一条在途请求，避免跨帧抢跑和随机种子交叉。"""

    def __init__(self, method, config):
        """建立流并保存服务回报的生效配置。"""
        self.pending = Queue()
        self.replies = method(iter(self.pending.get, None), timeout=600)
        ready = self.exchange(config)
        if not ready.HasField("ready"):
            raise RuntimeError("实时服务没有返回生效配置")
        self.ready = ready.ready

    def exchange(self, request):
        """等当前请求的回包后，调用方才会送下一条消息。"""
        self.pending.put(request)
        return next(self.replies)

    def close(self):
        """结束请求迭代器并取消 RPC，释放该流的时序状态。"""
        self.pending.put(None)
        self.replies.cancel()


def selected_frames(video, source_fps, target_fps, limit):
    """从单次解码结果按固定节拍选帧，保留从零开始的原录像帧号。"""
    due = 0
    for index in range(2**63):
        ok, bgr = video.read()
        if not ok:
            break
        if index / source_fps + 1e-9 < due / target_fps:
            continue
        yield index, bgr
        due += 1
        if due == limit:
            return


def masked_roi(depth, roi, sx, sy):
    """在指定回归帧令 ROI 全为无效深度，同时保留原始 VDA 输出供比较。"""
    x1, y1, x2, y2 = roi
    height, width = depth.shape
    depth = depth.copy()
    depth[
        max(0, min(int(y1 / sy), height - 1)):max(0, min(int(y2 / sy), height)),
        max(0, min(int(x1 / sx), width - 1)):max(0, min(int(x2 / sx), width)),
    ] = np.nan
    return depth


def check_result(reply, seq, timestamp):
    """检查服务保留了原帧号和时间戳，避免错位数据污染后续对比。"""
    if not reply.HasField("result") or reply.result.frame_seq != seq or reply.result.frame_time != timestamp:
        raise RuntimeError(f"服务回包与输入帧 {seq} 不匹配")
    return reply.result


def new_frame(depth_stream, detection_stream, trace, bgr, seq, usec, seed, roi, invalidate):
    """实际经两条 gRPC 流执行新链路，额外收集检测和过滤的中间结果。"""
    timestamp = Timestamp()
    timestamp.FromMicroseconds(usec)
    h, w = bgr.shape[:2]
    reply = depth_stream.exchange(pb.EstimateDepthRequest(frame=perception.FrameRequest(
        frame_seq=seq, frame_time=timestamp,
        image=common.Image(encoding=common.Image.ENCODING_RAW_BGR24, data=bgr.tobytes(), width=w, height=h),
    )))
    handoff = check_result(reply, seq, timestamp)
    if handoff.warmed_up:
        return {"warmup": True}
    h, w = handoff.image.height, handoff.image.width
    resized = np.frombuffer(handoff.image.data, dtype=np.uint8).reshape(h, w, 3)
    depth = np.frombuffer(handoff.depth_f32le, dtype="<f4").reshape(h, w)
    if invalidate:
        handoff.depth_f32le = masked_roi(depth, roi, handoff.scale_w, handoff.scale_h).tobytes()
    torch.manual_seed(seed)
    reply = detection_stream.exchange(pb.DetectPeopleRequest(frame=handoff))
    result = check_result(reply, seq, timestamp)
    candidates, selected = trace.pop(seq)
    detections = result.detections
    vectors = np.full((len(detections), detection_stream.ready.reid_dim), np.nan, dtype=np.float32)
    for index, det in enumerate(detections):
        if det.reid_feature:
            vectors[index] = det.reid_feature
    return dict(
        warmup=False, bgr=resized, depth=depth, boxes=candidates.boxes.cpu().numpy(),
        scores=candidates.scores.cpu().numpy(),
        masks=candidates.masks.cpu().numpy() if candidates.masks is not None else None,
        roi_valid=result.roi_depth_valid, gate=result.depth_gate,
        candidate_depths=selected.candidate_depths.cpu().numpy(), kept_indices=selected.indices.cpu().numpy(),
        kept_boxes=np.array([[d.box.x1, d.box.y1, d.box.x2, d.box.y2] for d in detections], np.float32).reshape(-1, 4),
        kept_scores=np.array([d.score for d in detections], np.float32),
        kept_depths=np.array([d.depth for d in detections], np.float32),
        reid=vectors, gmc=np.asarray(result.gmc_warp).reshape(2, 3),
    )


def compare(legacy, current):
    """按阶段计算最大绝对误差，单独标出形状及非有限值位置差异。"""
    differences = {}
    maxima = {}
    for key, atol in TOLERANCES.items():
        if key not in legacy and key not in current:
            continue
        left, right = legacy.get(key), current.get(key)
        if left is None or right is None:
            if left is not right:
                differences[key] = "数据存在性不同"
            continue
        left, right = np.asarray(left), np.asarray(right)
        if left.shape != right.shape:
            differences[key] = f"形状 {left.shape} / {right.shape}"
            continue
        if atol == 0:
            if not np.array_equal(left, right):
                differences[key] = "精确对照不一致"
            continue
        finite = np.isfinite(left)
        if not np.array_equal(finite, np.isfinite(right)) or not np.array_equal(left[~finite], right[~finite], equal_nan=True):
            differences[key] = "非有限值不同"
            continue
        maximum = float(np.max(np.abs(left[finite].astype(np.float64) - right[finite]), initial=0))
        maxima[key] = maximum
        if maximum > atol:
            differences[key] = f"最大绝对误差 {maximum:g}，容差 {atol:g}"
    return differences, maxima


def json_value(value):
    """把 NumPy 类型及非有限浮点值转为标准 JSON。"""
    if isinstance(value, np.ndarray):
        return json_value(value.tolist())
    if isinstance(value, list):
        return [json_value(item) for item in value]
    if isinstance(value, float) and not math.isfinite(value):
        return None
    return value


def export(output, arrays_path, meta, data):
    """默认写结构化结果和图像摘要，按需保存完整数组供定位。"""
    row = dict(meta)
    for key, value in data.items():
        if key in ARRAYS and value is not None:
            row[key] = {"shape": value.shape, "sha256": sha256(value.tobytes()).hexdigest()}
        else:
            row[key] = json_value(value)
    output.write(json.dumps(row, ensure_ascii=False, allow_nan=False) + "\n")
    if arrays_path is not None and not data["warmup"]:
        np.savez_compressed(arrays_path, **{key: data[key] for key in ARRAYS if data[key] is not None})


def file_sha256(path):
    """分块计算录像和权重的文件哈希，供后续回放核对输入。"""
    digest = sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def run(args, video, source_fps, output):
    """通过本机 Unix socket 回放两条 RPC 流，写出逐帧对照结果。"""
    trace = {}
    depth_service = DepthService(args.depth_weights, args.device)
    detection_service = PersonDetectionService(
        args.detector_weights, args.device,
        observe=lambda seq, candidates, selected: trace.update({seq: (candidates, selected)}),
    )
    server = grpc.server(ThreadPoolExecutor(max_workers=4), options=OPTIONS)
    rpc.add_DepthServiceServicer_to_server(depth_service, server)
    rpc.add_PersonDetectionServiceServicer_to_server(detection_service, server)
    transport = TemporaryDirectory(prefix="perception-replay-")
    target = f"unix:{transport.name}/replay.sock"
    server.add_insecure_port(target)
    server.start()
    active = []
    first = None
    failed = 0
    processed = 0
    maxima = {}
    coverage = {"empty": 0, "multiple": 0, "invalid_roi": 0, "retained_reid": 0, "warmups": 0}
    reference = None
    try:
        with (
            grpc.insecure_channel(target, options=OPTIONS) as channel,
            (output / "legacy.jsonl").open("w") as old_file,
            (output / "current.jsonl").open("w") as new_file,
            (output / "differences.jsonl").open("w") as diff_file,
        ):
            for seq, (source_index, bgr) in enumerate(selected_frames(video, source_fps, args.fps, args.frames), 1):
                reset = seq == 1 or seq in args.reset_at
                if reset:
                    for stream in active:
                        stream.close()
                    torch.backends.cudnn.benchmark = not args.deterministic
                    if reference is None:
                        reference = LegacyReference(ROOT / "legacy/RGBDSort", args.depth_weights, args.detector_weights, args.device, args.roi)
                    else:
                        reference.depth_model = None
                    cfg = pb.PersonDetectionStreamConfig(stream_id=f"replay-{seq}")
                    cfg.roi.CopyFrom(common.BBox(x1=args.roi[0], y1=args.roi[1], x2=args.roi[2], y2=args.roi[3]))
                    active = [
                        Stream(rpc.DepthServiceStub(channel).EstimateDepth,
                               pb.EstimateDepthRequest(config=pb.DepthStreamConfig(stream_id=cfg.stream_id))),
                        Stream(rpc.PersonDetectionServiceStub(channel).DetectPeople, pb.DetectPeopleRequest(config=cfg)),
                    ]

                invalidate = seq in args.invalidate_roi_at
                usec = round(source_index / source_fps * 1e6)
                meta = dict(seq=seq, source_index=source_index, source_time_us=usec,
                            input_sha256=sha256(bgr.tobytes()).hexdigest(), reset=reset, roi_invalidated=invalidate)
                torch.backends.cudnn.benchmark = not args.deterministic
                legacy = reference.infer(bgr, args.seed + seq, invalidate)
                torch.backends.cudnn.benchmark = args.current_cudnn_benchmark
                current = new_frame(*active, trace, bgr, seq, usec, args.seed + seq, args.roi, invalidate)
                diffs, frame_maxima = compare(legacy, current)
                for key, value in frame_maxima.items():
                    maxima[key] = max(maxima.get(key, 0), value)
                if diffs:
                    failed += 1
                    first = first or {**meta, "stage": next(iter(diffs)), "detail": next(iter(diffs.values()))}
                if current["warmup"]:
                    coverage["warmups"] += 1
                else:
                    coverage["empty"] += len(current["boxes"]) == 0
                    coverage["multiple"] += len(current["boxes"]) >= 2
                    coverage["invalid_roi"] += not current["roi_valid"]
                    coverage["retained_reid"] += int(np.isfinite(current["reid"]).all(axis=1).sum())
                processed += 1
                old_arrays = output / f"legacy-{seq:05}.npz" if args.save_arrays else None
                new_arrays = output / f"current-{seq:05}.npz" if args.save_arrays else None
                export(old_file, old_arrays, meta, legacy)
                export(new_file, new_arrays, meta, current)
                diff_file.write(json.dumps({**meta, "differences": diffs, "max_abs": frame_maxima}, ensure_ascii=False) + "\n")
    finally:
        for stream in active:
            stream.close()
        server.stop(0).wait()
        transport.cleanup()
    if processed <= coverage["warmups"]:
        raise RuntimeError("录像未产生可比较的推理帧")
    if max([*args.reset_at, *args.invalidate_roi_at], default=0) > processed:
        raise RuntimeError("录像提前结束，未覆盖指定的重置帧或 ROI 无效帧")
    return dict(processed=processed, failed_frames=failed, first_difference=first, max_abs=maxima, coverage=coverage)


def main():
    """解析固定回放条件，并以非零退出码报告超出容差的差异。"""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("video", type=Path)
    parser.add_argument("output", type=Path, help="用于写报告的新目录")
    parser.add_argument("--depth-weights", type=Path, default=ROOT / "legacy/RGBDSort/weights/video_depth_anything_vits.pth")
    parser.add_argument("--detector-weights", type=Path, default=ROOT / "legacy/RGBDSort/weights/yolo26m-seg.pt")
    parser.add_argument("--device", choices=("cpu", "cuda"), default="cuda")
    parser.add_argument("--frames", type=int, default=32)
    parser.add_argument("--fps", type=float, default=8)
    parser.add_argument("--seed", type=int, default=20261201)
    parser.add_argument("--roi", type=int, nargs=4, default=(800, 1000, 1200, 1100))
    parser.add_argument("--reset-at", type=int, nargs="*", default=[])
    parser.add_argument("--invalidate-roi-at", type=int, nargs="*", default=[])
    parser.add_argument("--save-arrays", action="store_true")
    parser.add_argument("--current-cudnn-benchmark", action="store_true", help="诊断时对齐旧入口的 cuDNN 设置")
    parser.add_argument("--deterministic", action="store_true", help="用同一套确定性 GPU 算子诊断数值差异")
    args = parser.parse_args()
    if args.deterministic and args.current_cudnn_benchmark:
        parser.error("确定性诊断与 cuDNN benchmark 不能同时开启")
    if args.device == "cpu":
        os.environ["CUDA_VISIBLE_DEVICES"] = ""
    if args.deterministic:
        os.environ.setdefault("CUBLAS_WORKSPACE_CONFIG", ":4096:8")
        torch.use_deterministic_algorithms(True)
        torch.backends.cudnn.allow_tf32 = False
        torch.backends.cuda.matmul.allow_tf32 = False
    video = cv2.VideoCapture(str(args.video))
    if not video.isOpened():
        parser.error("无法打开录像")
    try:
        source_fps = video.get(cv2.CAP_PROP_FPS)
        if not 0 < args.fps <= source_fps or args.frames < 2:
            parser.error("回放帧率必须在原录像帧率内，且至少选两帧")
        if args.roi[0] >= args.roi[2] or args.roi[1] >= args.roi[3]:
            parser.error("ROI 必须是有效的原图像素矩形")
        special = set(args.reset_at + args.invalidate_roi_at)
        if any(not 2 <= index <= args.frames for index in special):
            parser.error("重置和 ROI 无效帧必须在第 2 帧至 --frames 之间")
        if set(args.reset_at).intersection(args.invalidate_roi_at):
            parser.error("ROI 无效帧必须是正式推理帧")
        args.output.mkdir(parents=True)
        result = run(args, video, source_fps, args.output)
    finally:
        video.release()
    summary = dict(
        **result, input=str(args.video), source_fps=source_fps, replay_fps=args.fps,
        seed=args.seed, roi=args.roi, requested_frames=args.frames, reset_at=args.reset_at,
        invalidate_roi_at=args.invalidate_roi_at, tolerances=TOLERANCES,
        legacy_cudnn_benchmark=not args.deterministic,
        current_cudnn_benchmark=args.current_cudnn_benchmark, deterministic=args.deterministic,
        hashes=dict(video=file_sha256(args.video), depth_weights=file_sha256(args.depth_weights),
                    detector_weights=file_sha256(args.detector_weights)),
        versions=dict(
            python=sys.version.split()[0], torch=torch.__version__, numpy=np.__version__,
            opencv=cv2.__version__, ultralytics=ultralytics.__version__, grpc=grpc.__version__,
            cuda=torch.version.cuda, cudnn=torch.backends.cudnn.version(),
            gpu=torch.cuda.get_device_name() if args.device == "cuda" else None,
        ),
    )
    (args.output / "summary.json").write_text(json.dumps(summary, indent=2, ensure_ascii=False) + "\n")
    print(json.dumps(summary, ensure_ascii=False))
    raise SystemExit(bool(result["failed_frames"]))


if __name__ == "__main__":
    main()
