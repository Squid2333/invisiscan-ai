"""给旧轨迹和识别日志生成可复查的本地样本清单。"""

from argparse import ArgumentParser
from collections import defaultdict
from datetime import datetime
import hashlib
import json
from pathlib import Path
import re
from zoneinfo import ZoneInfo


def file_record(path, root):
    """按原始字节登记文件身份，复跑前可查出任何输入变化。"""
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1 << 20), b""):
            digest.update(block)
    return {"path": str(path.relative_to(root)), "sha256": digest.hexdigest()}


def inventory(root, logs, camera_id, location_id):
    """按秒核对旧日志，保留多条候选或元数据不足的原因。"""
    zone = ZoneInfo("Asia/Shanghai")
    by_time = defaultdict(list)
    for row in logs:
        started = datetime.fromisoformat(str(row["occurred_at"])).replace(microsecond=0)
        by_time[started].append(row)

    samples = []
    for body in sorted(root.glob("**/indoor/*/body")):
        track = body.parent
        match = re.fullmatch(r"(\d{8}_\d{6}\.\d{3})_ID\d+", track.name)
        if not match or not body.is_dir():
            continue
        started = datetime.strptime(match[1], "%Y%m%d_%H%M%S.%f")
        candidates = by_time[started.replace(microsecond=0)]
        image_files = sorted(body.glob("*.jpg"))
        points = track / f"{track.name}.txt"
        dimensions = set()
        if points.is_file():
            for line in points.read_text(encoding="utf-8").splitlines():
                fields = line.split(",")
                if len(fields) >= 7:
                    dimensions.add(tuple(map(int, fields[5:7])))
        confirmed = [row for row in candidates if row["camera_id"] == camera_id and row["location_id"] == location_id
                     and (str(row.get("path") or "").rstrip("/").endswith("/" + track.name)
                          or str(row.get("path") or "").rstrip("/").endswith("/" + started.strftime("%Y-%m-%d/%H:%M:%S"))
                          or row.get("path") == track.name)]
        evidence = None
        if not points.is_file() or len(dimensions) != 1 or not image_files:
            reason = "缺轨迹点、统一画幅或人体图"
        elif not candidates:
            reason = "旧库无同秒识别日志"
        elif len(confirmed) != 1:
            reason = "相机、站点和日志路径无法唯一对应"
        elif confirmed[0].get("picture_id") is None:
            reason = "旧日志无成功命中的模板"
        else:
            reason = None
            evidence = confirmed[0]
        height, width = next(iter(dimensions)) if len(dimensions) == 1 else (0, 0)
        samples.append({"sample": f"track-{len(samples) + 1:03d}", "started_at": started.replace(tzinfo=zone).isoformat(),
                        "frame_width": width, "frame_height": height,
                        "points": file_record(points, root) if points.is_file() else None,
                        "body": [dict(file_record(path, root), seq=seq) for seq, path in enumerate(image_files)],
                        "log_candidates": [row["id"] for row in candidates], "historical_log": evidence,
                        "pending_reason": reason})
    return samples


def main():
    """写入本机私有清单，终端只输出样本计数。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, required=True)
    parser.add_argument("--logs", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--camera-id", type=int)
    parser.add_argument("--location-id", type=int)
    args = parser.parse_args()
    root = args.root.resolve(strict=True)
    samples = inventory(root, json.loads(args.logs.read_text(encoding="utf-8")), args.camera_id, args.location_id)
    with args.output.open("x", encoding="utf-8") as output:
        json.dump({"version": 1, "root": str(root), "samples": samples}, output, ensure_ascii=False, indent=2)
    print(f"室内轨迹 {len(samples)} 条，关联成功识别日志 {sum(s['historical_log'] is not None for s in samples)} 条")


if __name__ == "__main__":
    main()
