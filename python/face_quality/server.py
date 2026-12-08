"""用原始裁剪图做两路对齐，在内存中完成 DSL-FIQA 评分。"""

from pathlib import Path
from threading import Lock

import cv2
import numpy as np
import torch
from facenet_pytorch import MTCNN
from PIL import Image
from pyhocon import ConfigFactory
from torchvision.transforms import functional as TF

from DSLFIQA.landmark_detection.network import FaceXFormer
from DSLFIQA.landmark_detection.postprocess import alignment_procedure, rotate_facial_area
from DSLFIQA.models.iqa import IQA, degradation_Encoder
from face_alignment import mtcnn as adaface_alignment
from face_service_images import decode_face_image, encode_face_image
from invisiscan.v1 import face_inference_pb2_grpc, face_pb2
from realtime_server import serve, server_parser


QUALITY_SIZE = 512
PATCH_LANDMARK_SIZE = 224
EMBEDDING_SIZE = (112, 112)
LANDMARK_MEAN = torch.tensor([0.485, 0.456, 0.406])[:, None, None]
LANDMARK_STD = torch.tensor([0.229, 0.224, 0.225])[:, None, None]
ADAFACE_REFERENCE = adaface_alignment.get_reference_facial_points(default_square=True)


def face_crop(image, box):
    """沿用旧版首个人脸框的 80% 外扩范围，保留原始像素。"""
    x1, y1, x2, y2 = box
    dx, dy = (x2 - x1) * 0.8, (y2 - y1) * 0.8
    bounds = (int(max(0, x1 - dx)), int(max(0, y1 - dy)),
              int(min(image.width, x2 + dx)), int(min(image.height, y2 + dy)))
    return image.crop(bounds)


def scoring_image(normalized, landmarks):
    """保留旧版的颜色还原和基于双眼的旋转，维持 DSL-FIQA 的输入口径。"""
    pixels = (normalized * LANDMARK_STD + LANDMARK_MEAN).clamp(0, 1)
    pixels = (pixels.permute(1, 2, 0).numpy() * 255).astype(np.uint8)
    rotated, angle, direction = alignment_procedure(
        pixels, landmarks[38].tolist(), landmarks[47].tolist(), landmarks[33].tolist(),
    )
    size = (QUALITY_SIZE, QUALITY_SIZE)
    x1, y1, x2, y2 = rotate_facial_area((0, 0, *size), angle, direction, size)
    return Image.fromarray(cv2.resize(rotated[y1:y2, x1:x2], size))


def embedding_image(source, landmarks):
    """将同一组关键点映回原始裁剪图，直接采样为 AdaFace 的五点对齐图。"""
    five_points = np.stack((landmarks[36:42].mean(axis=0), landmarks[42:48].mean(axis=0),
                            landmarks[30], landmarks[48], landmarks[54]))
    original_points = (five_points + 0.5) * (np.asarray(source.size) / QUALITY_SIZE) - 0.5
    warped = adaface_alignment.warp_and_crop_face(np.asarray(source), original_points, ADAFACE_REFERENCE,
                                                   crop_size=EMBEDDING_SIZE)
    return Image.fromarray(warped)


class QualityService(face_inference_pb2_grpc.FaceQualityServiceServicer):
    def __init__(self, weights: Path, landmark_weights: Path, config: Path):
        """启动时加载全部检查点，MTCNN 只用于在原始图上选取首个人脸框。"""
        self.device = torch.device("cuda:0")
        self.detector = MTCNN(keep_all=True)
        self.landmark_model = FaceXFormer()
        self.landmark_model.load_state_dict(torch.load(landmark_weights, map_location="cpu", weights_only=True))
        self.landmark_model.eval().to(self.device)

        self.config = ConfigFactory.parse_file(str(config))["Train"]
        self.degradation = degradation_Encoder()
        self.degradation.load_state_dict(torch.load(weights / "ckpt/custom/DE.pt", map_location="cpu",
                                                    weights_only=True), strict=False)
        self.degradation.eval().to(self.device)
        model_keys = ("embed_dim", "num_outputs", "dim_mlp", "patch_size", "img_size", "window_size",
                      "depths", "num_heads", "num_tab", "scale", "freq", "use_landmark", "add_mlp")
        self.iqa = IQA(**{key: self.config[key] for key in model_keys})
        self.iqa.load_state_dict(torch.load(weights / "ckpt/custom/IQA.pt", map_location="cpu",
                                          weights_only=True), strict=False)
        self.iqa.eval().to(self.device)

        # 旧模型用前向 hook 暂存特征，同一个模型实例一次只处理一张图。
        self.lock = Lock()

    def landmarks(self, source, size):
        """按旧版的双三次缩放与归一化取 68 点，坐标对应本次推理的像素网格。"""
        resized = source.resize((size, size), Image.Resampling.BICUBIC)
        normalized = (TF.to_tensor(resized) - LANDMARK_MEAN) / LANDMARK_STD
        task = torch.tensor([1], device=self.device)
        # FaceXFormer 按 task 分流，关键点推理不读取训练标签。
        points = self.landmark_model(normalized[None].to(self.device), {}, task)[0]
        self.landmark_model.multi_scale_features.clear()
        points = ((points.reshape(68, 2) + 1) * size - 1) / 2
        return normalized, points.cpu().numpy()

    def score(self, image, landmarks):
        """沿用旧版的 20 号种子、随机取块和关键点编号补齐，每张图独立采样。"""
        size = self.config["img_size"]
        count = self.config["num_crops"]
        landmark_count = self.config["num_landmark"]
        rng = np.random.RandomState(20)
        pixels = np.asarray(image, dtype=np.float32).transpose(2, 0, 1) / 255
        x, y = landmarks.T
        total = 0
        for _ in range(count):
            top, left = rng.randint(0, QUALITY_SIZE - size, size=2)
            indices = np.flatnonzero((top <= y) & (y <= top + size) & (left <= x) & (x <= left + size))
            indices = np.pad(indices, (0, landmark_count - indices.size), constant_values=len(landmarks) + 1)
            low, high = indices.min(), indices.max()
            points = ((indices - low) / (high - low + 1e-6)) * 2 - 1
            points = torch.as_tensor(points[None], device=self.device, dtype=torch.float32)
            patch = (pixels[:, top:top + size, left:left + size] - 0.5) / 0.5
            patch = torch.from_numpy(patch[None]).to(self.device)
            style, _ = self.degradation(patch)
            total += self.iqa(patch, style, points)
        return (total / count).item()

    def assess(self, image):
        """从原始裁剪图分出评分图和二轮特征图，各自保留对应的对齐方式。"""
        # 图像小于检测器的最小人脸尺寸时，MTCNN 无法构造图像金字塔。
        if min(image.size) < self.detector.min_face_size:
            return None
        boxes, _ = self.detector.detect(image)
        if boxes is None:
            return None
        original = face_crop(image, boxes[0])
        normalized, points = self.landmarks(original, QUALITY_SIZE)
        if not np.isfinite(points).all() or np.ptp(points[:, 0]) == 0 or np.ptp(points[:, 1]) == 0:
            return None
        quality_source = scoring_image(normalized, points)
        realigned = embedding_image(original, points)
        _, patch_points = self.landmarks(quality_source, PATCH_LANDMARK_SIZE)
        quality = self.score(quality_source, patch_points * (QUALITY_SIZE / PATCH_LANDMARK_SIZE))
        return quality, realigned

    @torch.inference_mode()
    def AssessQuality(self, request, context):
        """跳过坏图和未检出人脸的输入，按分数排序并保留原始索引。"""
        results = []
        for index, item in enumerate(request.faces):
            image = decode_face_image(item)
            if image is None:
                continue
            with self.lock:
                assessed = self.assess(image)
            if assessed is None:
                continue
            value, realigned = assessed
            results.append(face_pb2.QualityResult(input_index=index, quality=value,
                                                 realigned=encode_face_image(realigned)))
        results.sort(key=lambda result: result.quality, reverse=True)
        return face_pb2.AssessQualityResponse(results=results)


def main():
    """读入独立的权重目录和评分配置，模型就绪后开始监听。"""
    parser = server_parser("FaceXFormer 与 DSL-FIQA 人脸质量评估")
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument("--landmark-weights", type=Path, required=True)
    args = parser.parse_args()
    if args.device != "cuda":
        parser.error("旧版 DSL-FIQA 评分模型需要 CUDA")
    serve(face_inference_pb2_grpc.add_FaceQualityServiceServicer_to_server,
          QualityService(args.weights, args.landmark_weights, args.config), args)


if __name__ == "__main__":
    main()
