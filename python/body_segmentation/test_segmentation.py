import ast
import os
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Lock
from types import SimpleNamespace
import unittest

import cv2
import grpc
import numpy as np

from invisiscan.v1 import common_pb2, perception_pb2
from server import BodySegmentationService


ROOT = Path(__file__).resolve().parents[2]
LEGACY = ROOT / "legacy" / "RGBDSort"


class Context:
    def is_active(self):
        return True

    def abort(self, code, message):
        raise ValueError(code, message)


def jpeg(data):
    return common_pb2.Image(encoding=common_pb2.Image.ENCODING_JPEG, data=data)


class SegmentationTest(unittest.TestCase):
    def test_largest_mask_and_empty_position(self):
        service = BodySegmentationService.__new__(BodySegmentationService)
        service.lock, service.device = Lock(), "cpu"
        small = [[1, 1], [3, 1], [3, 2], [1, 2]]
        large = [[5, 5], [10, 5], [10, 9], [5, 9]]
        replies = iter([
            [SimpleNamespace(masks=SimpleNamespace(xy=[small, large, [[0, 0], [4, 4]]]))],
            [SimpleNamespace(masks=None)],
        ])
        def predict(_image, **kwargs):
            self.assertEqual(kwargs, dict(classes=[0], conf=0.8, verbose=False, device="cpu"))
            return next(replies)

        service.model = predict
        source = np.full((16, 16, 3), 180, np.uint8)
        _, encoded = cv2.imencode(".jpg", source)
        request = perception_pb2.SegmentBodiesRequest(images=[jpeg(encoded.tobytes())] * 2)
        result = service.SegmentBodies(request, Context()).results
        self.assertEqual(len(result), 2)
        self.assertEqual(result[0].mask_area, 20)
        self.assertFalse(result[1].HasField("image"))
        image = cv2.imdecode(np.frombuffer(result[0].image.data, np.uint8), cv2.IMREAD_COLOR)
        self.assertEqual(image.shape, source.shape)
        self.assertGreater(image[7, 7].min(), 170)
        self.assertLess(image[0, 0].max(), 6)
        with self.assertRaises(ValueError) as failure:
            service.SegmentBodies(perception_pb2.SegmentBodiesRequest(images=[jpeg(b"bad")]), Context())
        self.assertEqual(failure.exception.args[0], grpc.StatusCode.INVALID_ARGUMENT)

    def test_legacy_on_same_jpegs(self):
        source_folder = os.environ.get("INVISISCAN_SEG_TEST_IMAGES")
        if not source_folder:
            self.skipTest("给出历史 body JPEG 目录运行实测")
        images = sorted(Path(source_folder).glob("*.jpg"))[:5]
        self.assertTrue(images, "至少需要一张人体 JPEG")
        device = os.getenv("INVISISCAN_SEG_TEST_DEVICE", "cuda")
        service = BodySegmentationService(LEGACY / "weights" / "yolo11m-seg.pt", device)
        # 提取仓库旧函数本身，避免加载与分割无关的人脸依赖。
        path = LEGACY / "utils" / "track_utils.py"
        tree = ast.parse(path.read_text(encoding="utf-8"))
        fn = next(node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == "save_segs")
        namespace = dict(os=os, cv2=cv2, np=np)
        exec(compile(ast.Module(body=[fn], type_ignores=[]), str(path), "exec"), namespace)
        with TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "body").mkdir()
            request = perception_pb2.SegmentBodiesRequest()
            for path in images:
                data = path.read_bytes()
                (root / "body" / path.name).write_bytes(data)
                request.images.add().CopyFrom(jpeg(data))
            namespace["save_segs"](directory, lambda frame, **kw: service.model(frame, device=device, **kw))
            reply = service.SegmentBodies(request, Context())
            matched = 0
            for path, result in zip(images, reply.results, strict=True):
                legacy_path = root / "segs" / path.name
                self.assertEqual(result.HasField("image"), legacy_path.is_file(), path.name)
                if legacy_path.is_file():
                    self.assertEqual(result.image.data, legacy_path.read_bytes(), path.name)
                    self.assertGreater(result.mask_area, 0)
                    matched += 1
            self.assertGreater(matched, 0, "实测样本应至少包含一张有效分割图")
