"""以同一批原始 JPEG 对照旧评分流程和拆出的质量 RPC。"""

from argparse import ArgumentParser, Namespace
import json
from pathlib import Path
from tempfile import TemporaryDirectory


def reference(args):
    """在旧环境运行原版对齐及评分，把逐图分数存入私有参考文件。"""
    import torch
    from DSLFIQA.util import load_fiqa, predict_image_quality
    from landmark_detect import FaceXFormer, crop_and_align, landmark_detection
    from runtime_config import LANDMARK_MODEL_PATH

    device = "cuda:0"
    model = FaceXFormer().to(device)
    model.load_state_dict(torch.load(LANDMARK_MODEL_PATH, map_location="cpu")["state_dict_backbone"])
    model.eval()
    degradation, iqa, config = load_fiqa()
    scores = []
    with TemporaryDirectory() as directory, torch.no_grad():
        files = sorted(args.images.glob("*.jpg"))
        for index, source in enumerate(files):
            local = Path(directory) / f"{index}.jpg"
            local.symlink_to(source.resolve())
            legacy_args = Namespace(image_path=str(local), results_path=directory, img_size=512,
                                    device=device, bbox_margin_percentage=80)
            aligned = crop_and_align(legacy_args, model)
            if aligned.size != (512, 512):
                continue
            landmark_detection(legacy_args, model, aligned)
            score = predict_image_quality(str(Path(directory) / "img" / f"{index}.png"),
                                          config, degradation, iqa)
            scores.append({"file": source.name, "score": float(score[0])})
            if len(scores) == args.count:
                break
    if len(scores) != args.count:
        raise SystemExit(f"旧链路有效样本为 {len(scores)} 张，需要 {args.count} 张")
    args.reference.write_text(json.dumps(scores), encoding="utf-8")


def verify(args):
    """检查分数、批次索引、重复调用和二轮图走完 AdaFace RPC 的结果。"""
    from io import BytesIO
    import math

    import grpc
    from PIL import Image
    from invisiscan.v1 import common_pb2, face_inference_pb2_grpc, face_pb2

    scores = json.loads(args.reference.read_text(encoding="utf-8"))
    valid = [common_pb2.Image(encoding=common_pb2.Image.ENCODING_JPEG,
                              data=(args.images / row["file"]).read_bytes()) for row in scores]
    blank_jpeg = BytesIO()
    Image.new("RGB", (300, 500)).save(blank_jpeg, format="JPEG")
    blank = common_pb2.Image(encoding=common_pb2.Image.ENCODING_JPEG, data=blank_jpeg.getvalue())
    tiny_png = BytesIO()
    Image.new("RGB", (16, 16)).save(tiny_png, format="PNG")
    tiny = common_pb2.Image(encoding=common_pb2.Image.ENCODING_PNG, data=tiny_png.getvalue())
    invalid = common_pb2.Image(encoding=common_pb2.Image.ENCODING_JPEG, data=b"invalid")
    request = face_pb2.AssessQualityRequest(faces=[blank, *valid, invalid])
    options = [("grpc.max_send_message_length", 16 << 20)]
    with grpc.insecure_channel(args.quality, options=options) as channel:
        client = face_inference_pb2_grpc.FaceQualityServiceStub(channel)
        response = client.AssessQuality(request, timeout=180)
        replay = client.AssessQuality(request, timeout=180)
        assert response == replay, "同批输入重复调用的结果不同"
        empty = client.AssessQuality(face_pb2.AssessQualityRequest(faces=[blank, invalid, tiny]), timeout=15)
        assert not empty.results, "全失败批次应为空"

    expected = sorted(enumerate(scores, start=1), key=lambda row: row[1]["score"], reverse=True)
    assert [result.input_index for result in response.results] == [index for index, _ in expected], response
    errors = []
    for result, (_, row) in zip(response.results, expected):
        errors.append(abs(result.quality - row["score"]))
        with Image.open(BytesIO(result.realigned.data)) as realigned:
            assert realigned.format == "JPEG" and realigned.size == (112, 112)
        assert result.realigned.data != valid[result.input_index - 1].data
    assert max(errors) <= args.score_tolerance, errors

    with grpc.insecure_channel(args.embedding) as channel:
        embedding = face_inference_pb2_grpc.FaceEmbeddingServiceStub(channel).EmbedFaces(
            face_pb2.EmbedFacesRequest(faces=[row.realigned for row in response.results]), timeout=60)
    assert len(embedding.embeddings) == len(scores)
    for row in embedding.embeddings:
        assert row.ok and len(row.vector) == 512 and row.norm > 0
        assert math.isclose(sum(value * value for value in row.vector), 1, abs_tol=1e-5)
    print(f"{len(scores)} 张评分及排序通过，最大分数差 {max(errors):.8g}，二轮特征全部有效")


def main():
    """提供旧环境准备参考与新环境验证两个入口。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("reference", "verify"))
    parser.add_argument("--images", type=Path, required=True)
    parser.add_argument("--reference", type=Path, required=True)
    parser.add_argument("--count", type=int, default=3)
    parser.add_argument("--score-tolerance", type=float, default=1e-4)
    parser.add_argument("--quality", default="unix:///tmp/invisiscan-face-quality.sock")
    parser.add_argument("--embedding", default="unix:///tmp/invisiscan-face-embed.sock")
    args = parser.parse_args()
    if args.mode == "reference":
        reference(args)
    else:
        verify(args)


if __name__ == "__main__":
    main()
