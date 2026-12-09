"""从同一份轨迹清单生成旧版分类、分割及人脸识别参考。"""

from argparse import ArgumentParser
import ast
import hashlib
from io import BytesIO
import json
import os
from pathlib import Path
import sys


ROOT = Path(__file__).resolve().parents[2]


def digest(data):
    """用 JPEG 原始字节区分编码差异与模型差异。"""
    return hashlib.sha256(data).hexdigest()


def read_input(root, record):
    """在旧版推理前复核清单中的文件字节。"""
    data = (root / record["path"]).read_bytes()
    if digest(data) != record["sha256"]:
        raise ValueError(f"回放输入已变化 {record['path']}")
    return data


def write_json(path, value):
    """结果可能含模型特征，保存在本地私有目录。"""
    with path.open("x", encoding="utf-8") as output:
        json.dump(value, output, ensure_ascii=False)


def classify_and_segment(args, sample, root):
    """直接调用保留的 LSTM 与分割函数，隔离旧 worker 的队列及数据库逻辑。"""
    import cv2
    import numpy as np
    from ultralytics import YOLO

    legacy = ROOT / "legacy/RGBDSort"
    sys.path.insert(0, str(legacy))
    from LSTM.DoubleLSTM import load_LSTMmodel, lstm_predict_varlen

    args.output.mkdir(mode=0o700, parents=False, exist_ok=False)
    body = args.output / "body"
    body.mkdir()
    lines = read_input(root, sample["points"]).decode("utf-8").splitlines()
    for record in sample["body"]:
        (body / f"{record['seq']:05d}.jpg").write_bytes(read_input(root, record))
    weights = args.track_weights
    category, score, distribution = "discarded", 0, {}
    if len(lines) >= 5:
        model = load_LSTMmodel(str(weights / "lstm.pth"), device="cpu", labels_path=str(weights / "lstm_labels.json"))
        with np.load(weights / "lstm_norm.npz") as norm:
            category, score, distribution = lstm_predict_varlen(model, lines, confidence_threshold=.3,
                                                                 d_p1=float(norm["d_p1"]), d_p99=float(norm["d_p99"]),
                                                                 xy_is_center=False, return_details=True)
        # 旧模块还包含录像清理和图像搬运，只加载参考所需的原函数。
        code = legacy / "utils/track_utils.py"
        tree = ast.parse(code.read_text(encoding="utf-8"))
        node, = [entry for entry in tree.body if isinstance(entry, ast.FunctionDef) and entry.name == "save_segs"]
        namespace = {"cv2": cv2, "np": np, "os": os}
        exec(compile(ast.Module(body=[node], type_ignores=[]), str(code), "exec"), namespace)
        namespace["save_segs"](str(args.output), YOLO(str(weights / "yolo11m-seg.pt")))
    segments = {img.stem: digest(img.read_bytes()) for img in sorted((args.output / "segs").glob("*.jpg"))}
    write_json(args.output / "classification.json", {"sample": sample["sample"], "category": category,
                                                        "confidence": score, "probs": distribution, "segments": segments})


def recognize(args, sample):
    """用旧对齐、模板特征和两轮打分生成参考记录，原库连接不参与推理。"""
    import torch
    from PIL import Image

    legacy = ROOT / "legacy/AdaFace-master"
    sys.path.insert(0, str(legacy))
    from face_alignment import mtcnn

    if args.mtcnn_weights:
        sys.modules[mtcnn.PNet.__module__]._WEIGHTS_DIR = args.mtcnn_weights.resolve()
    from inference import align, load_pretrained_model, to_input
    from utils import compute_user, load_fiqa, process_folder, sort_images

    classification = json.loads((args.output / "classification.json").read_text(encoding="utf-8"))
    if classification["category"] != "indoor":
        write_json(args.output / "recognition.json", {"sample": sample["sample"], "decision": None})
        return
    model = load_pretrained_model()
    template_vectors, identities, query, frames = [], [], [], {}
    if args.templates:
        templates = json.loads(args.templates.read_text(encoding="utf-8"))["templates"]
    else:
        templates = []
    face_dir = args.output / "old_fiqa"
    face_dir.mkdir(mode=0o700)
    with torch.no_grad():
        for row in templates:
            data = read_input(args.templates.parent, {"path": row["file"], "sha256": row["sha256"]})
            with Image.open(BytesIO(data)) as source:
                face = align.get_aligned_face("", source.convert("RGB"))
            if face is None:
                continue
            feature, _ = model(to_input(face))
            template_vectors.append(feature)
            identities.append({"name": row["identity"], "user_id": row["identity"], "picture_id": row["picture_id"]})
        for img in sorted((args.output / "segs").glob("*.jpg")):
            face = align.get_aligned_face(img)
            if face is None:
                continue
            out = face_dir / img.name
            # 旧 save_faces 直接使用 PIL 默认 JPEG 编码。
            face.save(out)
            frame = {"aligned_sha256": digest(out.read_bytes())}
            with Image.open(out) as aligned:
                feature, norm = model(to_input(aligned))
            query.append(feature)
            frame.update(vector=feature[0].tolist(), norm=norm.item())
            frames[img.stem] = frame
        _, identity, score, picture = compute_user(identities, query, template_vectors, return_picture_id=True)
        result = {"sample": sample["sample"], "frames": frames, "round1_score": score, "rounds": 1,
                  "identity": identity, "picture_id": picture, "score": score,
                  "decision": "matched" if frames else "no_face"}
        if frames and score <= .35:
            degradation, iqa, config = load_fiqa()
            process_folder(str(face_dir), degradation, iqa, config)
            top = sort_images(str(face_dir / "dsl"))
            second = []
            quality = None
            if top:
                path = face_dir / "dsl" / top[0]
                quality = float(path.stem)
                second_digest = digest(path.read_bytes())
                with Image.open(path) as aligned:
                    feature, _ = model(to_input(aligned))
                second.append(feature)
                result["best_frames"] = [seq for seq, value in frames.items() if value["aligned_sha256"] == second_digest]
            _, identity, score, picture = compute_user(identities, second, template_vectors, return_picture_id=True)
            matched = score >= .349
            decision = "matched" if matched else "enrolled" if quality is not None and quality >= .15 else "unmatched"
            result.update(rounds=2, round2_score=score, quality=quality, score=score, decision=decision,
                          identity=identity if matched else None, picture_id=picture if matched else None)
    write_json(args.output / "recognition.json", result)


def main():
    """两种入口可使用各自独立的旧 Python 环境。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("stage", choices=("classify-segment", "recognize"))
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--sample", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--track-weights", type=Path, default=ROOT / "legacy/RGBDSort/weights")
    parser.add_argument("--templates", type=Path)
    parser.add_argument("--mtcnn-weights", type=Path)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    sample, = [row for row in manifest["samples"] if row["sample"] == args.sample]
    if args.stage == "classify-segment":
        classify_and_segment(args, sample, Path(manifest["root"]))
    else:
        recognize(args, sample)


if __name__ == "__main__":
    main()
