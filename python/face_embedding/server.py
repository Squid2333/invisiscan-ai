"""独立 AdaFace 特征服务。"""

import numpy as np
import torch

from face_service_images import decode_face_image
from invisiscan.v1 import face_inference_pb2_grpc, face_pb2
from net import build_model
from realtime_server import serve, server_parser


def to_input(image):
    """保留旧 to_input 的 RGB 转 BGR、缩放及 CHW 排列。"""
    features = ((np.asarray(image)[:, :, ::-1] / 255.0) - 0.5) / 0.5
    return torch.from_numpy(np.ascontiguousarray(features.transpose(2, 0, 1), dtype=np.float32))


class EmbeddingService(face_inference_pb2_grpc.FaceEmbeddingServiceServicer):
    def __init__(self, weights, device, model_name):
        """加载由原 AdaFace 检查点提取的模型参数。"""
        self.device = device
        self.model_name = model_name
        self.model = build_model("ir_50")
        self.model.load_state_dict(torch.load(weights, map_location="cpu", weights_only=True))
        self.model.to(device).eval()

    @torch.inference_mode()
    def EmbedFaces(self, request, context):
        """按输入顺序计算特征，拒绝将尺寸不匹配的图片作为对齐图。"""
        response = face_pb2.EmbedFacesResponse(model=self.model_name)
        for item in request.faces:
            result = response.embeddings.add()
            image = decode_face_image(item)
            if image is None or image.size != (112, 112):
                continue
            feature, norm = self.model(to_input(image).unsqueeze(0).to(self.device))
            result.ok = True
            result.vector.extend(feature[0].tolist())
            result.norm = float(norm.item())
        return response


def main():
    """读取模型标识和权重文件，启动特征 RPC。"""
    parser = server_parser("AdaFace 人脸特征")
    parser.set_defaults(device="cpu")
    parser.add_argument("--model-name", default="adaface_ir50_ms1mv2")
    args = parser.parse_args()
    serve(face_inference_pb2_grpc.add_FaceEmbeddingServiceServicer_to_server,
          EmbeddingService(args.weights, args.device, args.model_name), args)


if __name__ == "__main__":
    main()
