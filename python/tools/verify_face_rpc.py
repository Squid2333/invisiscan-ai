"""用旧版原图与参考特征，验收真实对齐和特征 RPC。"""

import argparse
from io import BytesIO
import json
from pathlib import Path

import numpy as np
from PIL import Image

def message(data):
    """保持模板原始 JPEG 字节，交给服务解码。"""
    from invisiscan.v1 import common_pb2

    return common_pb2.Image(encoding=common_pb2.Image.ENCODING_JPEG, data=data)


def reference(args):
    """将同一批图交给旧版入口，记录可提取特征的 20 项基线。"""
    import sys
    import torch
    from face_alignment import mtcnn

    sys.modules[mtcnn.PNet.__module__]._WEIGHTS_DIR = args.mtcnn_weights.resolve()
    from inference import align, load_pretrained_model, to_input

    model = load_pretrained_model()
    rows = []
    with torch.inference_mode():
        for path in sorted(args.images.glob("*.jpg")):
            face = align.get_aligned_face(path)
            if face is None:
                continue
            vector, _ = model(to_input(face))
            jpeg = BytesIO()
            face.save(jpeg, "JPEG", quality=95)
            jpeg.seek(0)
            with Image.open(jpeg) as decoded:
                jpeg_vector, norm = model(to_input(decoded))
            rows.append({"file": path.name, "pixels": np.asarray(face).tolist(),
                         "vector": vector[0].tolist(), "jpeg_vector": jpeg_vector[0].tolist(), "norm": norm.item()})
            if len(rows) == 20:
                break
    if len(rows) != 20:
        raise RuntimeError("参考目录需有 20 张可提取特征的旧图")
    args.reference.write_text(json.dumps(rows), encoding="utf-8")


def verify(args):
    """通过两个真实端点验收顺序、JPEG 对齐结果和逐张相似度。"""
    import grpc
    from face_service_images import decode_face_image
    from invisiscan.v1 import face_inference_pb2_grpc, face_pb2

    rows = json.loads(args.reference.read_text(encoding="utf-8"))
    blank = BytesIO()
    Image.new("RGB", (112, 112)).save(blank, "JPEG")
    inputs = [message((args.images / row["file"]).read_bytes()) for row in rows]
    inputs.insert(1, message(blank.getvalue()))
    aligned = []
    with grpc.insecure_channel(args.alignment) as channel:
        client = face_inference_pb2_grpc.FaceAlignmentServiceStub(channel)
        request = face_pb2.AlignFacesRequest()
        for picture in inputs:
            if request.images and request.ByteSize() + picture.ByteSize() + 8 > 16 << 20:
                aligned.extend(client.AlignFaces(request, timeout=90).faces)
                request.Clear()
            request.images.add().CopyFrom(picture)
        aligned.extend(client.AlignFaces(request, timeout=90).faces)
    assert len(aligned) == 21 and not aligned.pop(1).found
    faces = []
    for result, row in zip(aligned, rows):
        assert result.found
        expected = BytesIO()
        Image.fromarray(np.asarray(row["pixels"], dtype=np.uint8)).save(expected, "JPEG", quality=95)
        actual = decode_face_image(result.image)
        assert actual.size == (112, 112)
        with Image.open(expected) as baseline:
            np.testing.assert_array_equal(np.asarray(actual), np.asarray(baseline))
        faces.append(result.image)

    faces.insert(1, message(b"bad jpeg"))
    with grpc.insecure_channel(args.embedding) as channel:
        client = face_inference_pb2_grpc.FaceEmbeddingServiceStub(channel)
        reply = client.EmbedFaces(face_pb2.EmbedFacesRequest(faces=faces), timeout=90)
    embeddings = list(reply.embeddings)
    assert reply.model == "adaface_ir50_ms1mv2"
    assert len(embeddings) == 21 and not embeddings.pop(1).ok
    values = []
    for result, row in zip(embeddings, rows):
        assert result.ok and len(result.vector) == 512 and result.norm > 0
        v, w = np.asarray(result.vector), np.asarray(row["vector"])
        cosine = float(v @ w / (np.linalg.norm(v) * np.linalg.norm(w)))
        assert cosine > 0.995, cosine
        assert abs(np.linalg.norm(v) - 1) < 1e-5
        np.testing.assert_allclose(v, row["jpeg_vector"], atol=1e-5, rtol=0)
        np.testing.assert_allclose(result.norm, row["norm"], atol=1e-3, rtol=0)
        values.append(cosine)
    print(f"完整 RPC 对照 {len(values)} 张，最低余弦相似度 {min(values):.8f}")


def main():
    """参考环境生成旧版输出，干净推理环境验收 RPC。"""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("reference", "verify"))
    parser.add_argument("--images", type=Path, required=True)
    parser.add_argument("--reference", type=Path, required=True)
    parser.add_argument("--mtcnn-weights", type=Path)
    parser.add_argument("--alignment")
    parser.add_argument("--embedding")
    args = parser.parse_args()
    if args.mode == "reference":
        reference(args)
    else:
        verify(args)


if __name__ == "__main__":
    main()
