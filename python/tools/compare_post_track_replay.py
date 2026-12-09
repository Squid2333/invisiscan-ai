"""按阶段汇总旧版和 Go 轨迹回放结果。"""

from argparse import ArgumentParser
import base64
import hashlib
import json
import math
from pathlib import Path


# 4.5 要求最终识别分数的绝对差严格小于此值。
RECOGNITION_SCORE_DELTA_LIMIT = 0.01


def image_hash(image):
    """用图像原始字节比较各阶段的编码产物。"""
    return hashlib.sha256(base64.b64decode(image["data"])).hexdigest()


def calls(trace, method):
    """按处理顺序读取同一 RPC 的请求和响应。"""
    return [row for row in trace if row["method"].endswith("/" + method)]


def cosine(left, right):
    """向量对照保留实际相似度，便于和模板验收口径区分。"""
    if len(left) != len(right) or not left:
        raise ValueError("特征维度不匹配")
    return sum(a*b for a, b in zip(left, right)) / math.sqrt(sum(a*a for a in left) * sum(b*b for b in right))


def compare(classification, recognition, current):
    """把 RPC 批次恢复到图像序号，再统计最早发生差异的阶段。"""
    trace = current["rpc"]
    result = {"sample": current["sample"], "old_status": classification["category"], "new_status": current["category"]}
    if any(result["sample"] != row["sample"] for row in (classification, recognition)):
        raise ValueError("回放样本标识不一致")
    issues = []
    classified = calls(trace, "ClassifyTrajectory")
    current_probs = classified[0]["reply"].get("probs", {}) if classified else {}
    old_probs = classification["probs"]
    labels = set(current_probs) | set(old_probs)
    prob_error = max((abs(current_probs.get(label, 0) - old_probs.get(label, 0)) for label in labels), default=0)
    result["classification"] = {"max_abs_probability_delta": prob_error}
    if result["old_status"] != result["new_status"] or prob_error > 1e-5:
        issues.append("classification")

    body = [row["Seq"] for row in current["images"] if row["Kind"] == "body"]
    seg_rows = [item for row in calls(trace, "SegmentBodies") for item in row["reply"].get("results", [])]
    new_segs = {f"{seq:05}": image_hash(row["image"]) for seq, row in zip(body, seg_rows) if "image" in row}
    old_segs = classification["segments"]
    seg_delta = sorted(seq for seq in set(old_segs) | set(new_segs) if old_segs.get(seq) != new_segs.get(seq))
    result["segments"] = {"old": len(old_segs), "new": len(new_segs), "first_different_seq": next(iter(seg_delta), None)}
    if seg_delta:
        issues.append("segmentation")

    aligned = [item for row in calls(trace, "AlignFaces") for item in row["reply"].get("faces", [])]
    new_faces = {seq: image_hash(row["image"]) for seq, row in zip(new_segs, aligned) if row.get("found")}
    old_faces = recognition.get("frames", {})
    face_delta = sorted(seq for seq in set(old_faces) | set(new_faces)
                        if old_faces.get(seq, {}).get("aligned_sha256") != new_faces.get(seq))
    result["aligned_faces"] = {"old": len(old_faces), "new": len(new_faces), "first_different_seq": next(iter(face_delta), None)}
    if face_delta:
        issues.append("alignment")

    first_features = []
    for row in trace:
        if row["method"].endswith("/AssessQuality"):
            break
        if row["method"].endswith("/EmbedFaces"):
            first_features.extend(row["reply"].get("embeddings", []))
    vectors = {seq: row["vector"] for seq, row in zip(new_faces, first_features) if row.get("ok")}
    similarities = [cosine(old_faces[seq]["vector"], vectors[seq]) for seq in sorted(set(old_faces) & set(vectors))]
    result["embeddings"] = {"paired": len(similarities), "minimum_cosine": min(similarities, default=None)}
    if set(old_faces) != set(vectors) or any(value < 1 - 1e-6 for value in similarities):
        issues.append("embedding")

    quality_batches = calls(trace, "AssessQuality")
    best = None
    ranked = list(new_faces)
    step = max(1, len(ranked) // 20)
    candidates = ranked[::step][:20]
    cursor = 0
    for row in quality_batches:
        for item in row["reply"].get("results", []):
            seq = candidates[cursor + item.get("input_index", 0)]
            choice = (item.get("quality", 0), -int(seq), seq)
            if best is None or choice > best:
                best = choice
        cursor += len(row["request"]["faces"])
    result["quality"] = {"old": recognition.get("quality"), "new": best[0] if best else None,
                         "old_best_frames": recognition.get("best_frames"), "new_best_frame": best[2] if best else None}
    if best and best[2] not in (recognition.get("best_frames") or []):
        issues.append("quality_selection")

    log = current.get("log", {})
    score, old_score = log.get("Score"), recognition.get("score")
    absolute_delta = abs(score - old_score) if score is not None and old_score is not None else None
    score_delta_passed = absolute_delta < RECOGNITION_SCORE_DELTA_LIMIT if absolute_delta is not None else None
    result["recognition"] = {"old_decision": recognition.get("decision"), "new_decision": log.get("Decision"),
                             "old_score": old_score, "new_score": score, "score_abs_delta": absolute_delta,
                             "score_abs_delta_limit": RECOGNITION_SCORE_DELTA_LIMIT,
                             "score_delta_passed": score_delta_passed,
                             "same_identity": (recognition.get("identity") == current.get("identity")
                                               if recognition.get("identity") is not None else None),
                             "old_round_scores": [recognition.get("round1_score"), recognition.get("round2_score")],
                             "new_round_scores": current.get("round_scores"),
                             "has_historical_log": current.get("historical_log") is not None,
                             "template_manifest": bool(current.get("template_manifest"))}
    if result["recognition"]["old_decision"] != result["recognition"]["new_decision"] or score_delta_passed is False:
        issues.append("recognition")
    result["first_difference"] = next(iter(issues), None)
    return result


def main():
    """输出可读摘要，详细 RPC 记录仍留在本地。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("--legacy", type=Path, required=True)
    parser.add_argument("--current", type=Path, required=True)
    parser.add_argument("--report", type=Path, required=True)
    args = parser.parse_args()
    files = [args.legacy / "classification.json", args.legacy / "recognition.json", args.current]
    result = compare(*(json.loads(path.read_text(encoding="utf-8")) for path in files))
    with args.report.open("x", encoding="utf-8") as output:
        json.dump(result, output, ensure_ascii=False, indent=2)
    print(json.dumps(result, ensure_ascii=False))


if __name__ == "__main__":
    main()
