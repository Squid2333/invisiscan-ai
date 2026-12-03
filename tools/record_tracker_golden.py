"""用旧版 BoT-SORT 生成黄金 JSONL，并在无 GPU 模式下逐帧核对。"""

import argparse
from hashlib import sha256
from importlib.metadata import version
import json
from pathlib import Path
import re
import sys
from types import SimpleNamespace
from unittest.mock import patch

import numpy as np
from ultralytics.engine.results import Boxes
from ultralytics.trackers.bot_sort import BOTSORT
from ultralytics.trackers.utils import matching


ROOT = Path(__file__).resolve().parents[1]
LEGACY_ENTRY = ROOT / "legacy/RGBDSort/RGBsort.py"
FRAME_RATE = 15  # 旧入口的 display_fps，独立于录像采样率。
TRACKER_ARGS = {
    "track_high_thresh": 0.1, "track_low_thresh": 0.1, "new_track_thresh": 0.1,
    "track_buffer": 18, "match_thresh": 0.8, "fuse_score": True,
    "gmc_method": "sparseOptFlow", "proximity_thresh": 0.5, "appearance_thresh": 0.8,
    "with_reid": True, "model": "auto",
}
IDENTITY = [[1, 0, 0], [0, 1, 0]]
FEATURE_DIM = 512
OUTPUT_COLUMNS = ["x1", "y1", "x2", "y2", "track_id", "score", "class_id", "detection_index"]


def digest(path):
    """计算源报告和生成文件的摘要，去除对机器路径的依赖。"""
    result = sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            result.update(chunk)
    return result.hexdigest()


def rows(path):
    """逐行读取 JSONL，保持录像的更新顺序。"""
    with path.open() as source:
        for line in source:
            yield json.loads(line)


class FrozenInputs:
    """在原版 update 内提供同帧的外观向量和仿射矩阵。"""

    def __init__(self, data, boxes):
        """使用旧版的 float32 分数切分跟踪输入，空向量留给低分框。"""
        high = boxes.conf >= TRACKER_ARGS["track_high_thresh"]
        self.high_boxes = boxes[high]
        self.features = np.asarray(
            [item["reid"] for item, keep in zip(data["detections"], high) if keep], dtype=np.float32
        ).reshape(len(self.high_boxes), FEATURE_DIM)
        if not np.isfinite(self.features).all() or np.any(np.linalg.norm(self.features, axis=1) == 0):
            raise ValueError("高分检测框必须有有限的非零 ReID 向量")
        self.warp = np.asarray(data["gmc"], dtype=np.float64)
        if self.warp.shape != (2, 3) or not np.isfinite(self.warp).all():
            raise ValueError("GMC 必须是有限的 2×3 矩阵")
        self.used_warp = False
        self.used_features = False

    def encode(self, _frame, xywh_and_index):
        """确认跟踪器用于 ReID 的框和索引仍对应冻结的高分框。"""
        np.testing.assert_array_equal(xywh_and_index[:, :4], self.high_boxes.xywh)
        np.testing.assert_array_equal(xywh_and_index[:, 4], np.arange(len(self.high_boxes)))
        self.used_features = True
        # 旧版会原地归一化特征，不能让它改动原始输入。
        return self.features.copy()

    def apply(self, _frame, xyxy):
        """确认 GMC 收到的是同一批高分框，再返回已录制矩阵。"""
        np.testing.assert_array_equal(xyxy, self.high_boxes.xyxy)
        self.used_warp = True
        return self.warp


def traced_update(tracker, boxes, image, traces):
    """只观察当前帧的原版关联调用，保留原代价计算与 LAPJV 求解。"""
    distances = tracker.get_dists
    solve = matching.linear_assignment
    orders, calls = [], []

    def capture_order(tracks, detections):
        """记录当轮矩阵的轨迹行和高分检测列各自代表谁。"""
        orders.append({
            "track_ids": [int(track.track_id) for track in tracks],
            "detection_indices": [int(item.idx) for item in detections],
        })
        return distances(tracks, detections)

    def capture_assignment(costs, thresh, *args, **kwargs):
        """原样返回旧库分配结果，并留存用于定位的矩阵、门限和索引。"""
        matches, rows, cols = solve(costs, thresh, *args, **kwargs)
        calls.append({
            "costs": costs.tolist(), "limit": thresh,
            "matches": [[int(i), int(j)] for i, j in matches],
            "unmatched_rows": [int(i) for i in rows],
            "unmatched_cols": [int(j) for j in cols],
        })
        return matches, rows, cols

    with patch.object(tracker, "get_dists", capture_order), patch.object(
        matching, "linear_assignment", capture_assignment
    ):
        result = tracker.update(boxes, image, None)
    # 中间一次是低分匹配。旧版配置下它没有检测列，Go 直接沿用未匹配轨迹。
    if len(orders) != 2 or len(calls) != 3 or any(calls[1]["costs"]):
        raise RuntimeError("旧版关联轮次与当前配置不匹配")
    for stage, order, call in zip(("confirmed_or_lost", "unconfirmed"), orders, (calls[0], calls[2]), strict=True):
        traces.append({"stage": stage, **order, **call})
    return result


def updates(inputs, trace_seq=None, traces=None):
    """依次执行原版 update，并观察输出及内部轨迹列表。"""
    tracker = None
    for data in inputs:
        if data["reset"]:
            tracker = BOTSORT(SimpleNamespace(**TRACKER_ARGS), frame_rate=FRAME_RATE)
        if tracker is None:
            raise ValueError("每个用例必须从重置帧开始")
        boxes = Boxes(
            np.asarray(
                [[*item["xyxy"], item["score"], 0] for item in data["detections"]],
                dtype=np.float32,
            ).reshape(-1, 6), orig_shape=tuple(data["image_shape"]),
        )
        frozen = FrozenInputs(data, boxes)
        tracker.encoder = frozen.encode
        tracker.gmc = frozen
        # 旧版在 img 非空时应用 GMC。两个图像相关入口已经由冻结数据提供。
        image = np.empty((0, 0, 3), dtype=np.uint8)
        if data["seq"] == trace_seq:
            result = traced_update(tracker, boxes, image, traces)
        else:
            result = tracker.update(boxes, image, None)
        if not frozen.used_warp or frozen.used_features != bool(len(frozen.high_boxes)):
            raise RuntimeError(f"跟踪器没有按预期消费输入，seq={data['seq']}")
        yield {
            "tracker_frame": tracker.frame_id,
            "rows": result.tolist(),
            "tracked": [
                {"id": track.track_id, "activated": track.is_activated}
                for track in tracker.tracked_stracks
            ],
            "lost_ids": sorted({track.track_id for track in tracker.lost_stracks}),
            "removed_ids": sorted({track.track_id for track in tracker.removed_stracks}),
        }


def perception_inputs(path):
    """转换 2.5 保存的旧链路输出，跳过预热帧并保留重置点。"""
    reset = False
    for frame in rows(path):
        reset |= frame["reset"]
        if frame["warmup"]:
            continue
        yield {
            "seq": frame["seq"], "reset": reset,
            "source_index": frame["source_index"], "source_time_us": frame["source_time_us"],
            "image_sha256": frame["input_sha256"], "image_shape": frame["bgr"]["shape"][:2],
            "detections": [
                {"xyxy": box, "score": score, "reid": None if all(v is None for v in reid) else reid}
                for box, score, reid in zip(frame["kept_boxes"], frame["kept_scores"], frame["reid"], strict=True)
            ],
            "gmc": frame["gmc"],
        }
        reset = False


def detection(x, score=0.95, person=0):
    """用正交的单位向量表示不同个体，便于检查外观关联。"""
    feature = [0.0] * FEATURE_DIM
    feature[person] = 1.0
    return {"xyxy": [x, 20, x + 40, 100], "score": score, "reid": feature if score >= 0.1 else None}


def synthetic_inputs():
    """提供录像中难以稳定复现的门限、激活、丢失及顺序变化。"""
    lifecycle = [
        [detection(20, 0.1), detection(120, 0.099)],
        [detection(20), detection(155, person=1)],
        [detection(20)],
        [],
        [detection(20)],
        *([[]] * 11),
        [detection(20)], [detection(20)],
    ]
    crossing = [
        [detection(10), detection(48, person=1)],
        [detection(38, person=1), detection(20)],
        [detection(28, person=1), detection(29)],
        [detection(38)],
        [detection(18, person=1), detection(48)],
        [detection(58), detection(8, person=1)],
    ]
    for name, frames in (("threshold-lifecycle", lifecycle), ("crossing-reid", crossing)):
        yield name, [
            {"seq": seq, "reset": seq == 1, "image_shape": [160, 240],
             "detections": items, "gmc": IDENTITY}
            for seq, items in enumerate(frames, 1)
        ]


def run_cases(output, reports):
    """把原始输入及旧版期望写入同一行，并记录来源和依赖。"""
    cases = [(name, inputs, {"kind": "synthetic"}) for name, inputs in synthetic_inputs()]
    for spec in reports:
        name, _, path = spec.partition("=")
        if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", name) or not path:
            raise ValueError("--perception 格式为 样本名=2.5报告目录")
        report = Path(path)
        source = report / "legacy.jsonl"
        summary = json.loads((report / "summary.json").read_text())
        cases.append((name, perception_inputs(source), {
            "kind": "perception-legacy-export", "report_dir": report.name,
            "legacy_jsonl_sha256": digest(source), "input_sha256": summary["hashes"],
            "versions": summary["versions"],
        }))
    names = [name for name, _, _ in cases]
    if len(names) != len(set(names)):
        raise ValueError("样本名不能重复")

    output.mkdir(parents=True)
    manifest = {
        "format_version": 1, "frame_rate": FRAME_RATE,
        "max_time_lost": int(FRAME_RATE / 30 * TRACKER_ARGS["track_buffer"]),
        "tracker_args": TRACKER_ARGS, "feature_dim": FEATURE_DIM, "output_columns": OUTPUT_COLUMNS,
        "legacy_entry_sha256": digest(LEGACY_ENTRY),
        "runtime": {"python": sys.version.split()[0], **{
            lib: version(lib) for lib in ("ultralytics", "lap", "numpy", "scipy", "torch")
        }},
        "cases": {},
    }
    for name, inputs, source in cases:
        frames = list(inputs)
        if not frames:
            raise ValueError(f"样本 {name} 未产生跟踪输入")
        path = output / f"{name}.jsonl"
        totals = dict(frames=0, resets=0, empty=0, multi_person=0, motion=0, output_rows=0, removal_frames=0)
        last_removed = []
        with path.open("w") as dest:
            for data, expected in zip(frames, updates(frames), strict=True):
                dest.write(json.dumps({"input": data, "expected": expected}, allow_nan=False, separators=(",", ":")) + "\n")
                if data["reset"]:
                    last_removed = []
                totals["frames"] += 1
                totals["resets"] += data["reset"]
                totals["empty"] += not data["detections"]
                totals["multi_person"] += len(data["detections"]) >= 2
                totals["motion"] += data["gmc"] != IDENTITY
                totals["output_rows"] += len(expected["rows"])
                totals["removal_frames"] += expected["removed_ids"] != last_removed
                last_removed = expected["removed_ids"]
        manifest["cases"][name] = {"source": source, "sha256": digest(path), **totals}
    (output / "manifest.json").write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + "\n")


def verify(directory):
    """从磁盘重新读取冻结输入，逐帧比较旧版输出和文件哈希。"""
    manifest = json.loads((directory / "manifest.json").read_text())
    if (manifest["format_version"], manifest["frame_rate"], manifest["tracker_args"]) != (1, FRAME_RATE, TRACKER_ARGS):
        raise ValueError("黄金数据格式或跟踪参数与当前工具不一致")
    for name, case in manifest["cases"].items():
        path = directory / f"{name}.jsonl"
        if digest(path) != case["sha256"]:
            raise ValueError(f"黄金数据的 SHA256 已变化：{path}")
        frames = list(rows(path))
        if len(frames) != case["frames"]:
            raise ValueError(f"黄金帧数不符：{path}")
        actual = updates(row["input"] for row in frames)
        for row, observed in zip(frames, actual, strict=True):
            for key, expected in row["expected"].items():
                if observed[key] != expected:
                    raise ValueError(f"{name} seq={row['input']['seq']} 首个差异：{key}")
        print(f"{name}: {len(frames)} 帧完全一致")


def trace_frame(directory, name, seq):
    """从该段开头回放到指定帧，输出可与 Go 报告逐行对照的旧版代价。"""
    manifest = json.loads((directory / "manifest.json").read_text())
    path = directory / f"{name}.jsonl"
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", name) or name not in manifest["cases"]:
        raise ValueError(f"未知黄金样本：{name}")
    if digest(path) != manifest["cases"][name]["sha256"]:
        raise ValueError(f"黄金数据的 SHA256 已变化：{path}")
    associations = []
    for observed in updates((row["input"] for row in rows(path)), seq, associations):
        if associations:
            print(json.dumps({"name": name, "seq": seq, "expected": observed,
                              "legacy_associations": associations}, indent=2, allow_nan=False))
            return
    raise ValueError(f"{name} 没有 seq={seq}")


def main():
    """分别提供制作、回放及指定帧的关联诊断。"""
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    record = commands.add_parser("record")
    record.add_argument("output", type=Path, help="用于写黄金数据的新目录")
    record.add_argument("--perception", action="append", default=[], metavar="名称=报告目录")
    replay = commands.add_parser("verify")
    replay.add_argument("output", type=Path)
    trace = commands.add_parser("trace")
    trace.add_argument("output", type=Path)
    trace.add_argument("case")
    trace.add_argument("seq", type=int)
    args = parser.parse_args()
    for package, baseline in (("ultralytics", "8.3.229"), ("lap", "0.5.12")):
        if version(package) != baseline:
            parser.error(f"旧跟踪器要求 {package}=={baseline}，当前为 {version(package)}")
    if args.action == "record":
        run_cases(args.output, args.perception)
    elif args.action == "verify":
        verify(args.output)
    else:
        trace_frame(args.output, args.case, args.seq)


if __name__ == "__main__":
    main()
