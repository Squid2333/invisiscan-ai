"""独立 MTCNN 对齐服务。"""

from pathlib import Path

import torch

from face_alignment import mtcnn
from face_service_images import decode_face_image, encode_face_image
from invisiscan.v1 import face_inference_pb2_grpc, face_pb2
from mtcnn_pytorch.src import get_nets
from realtime_server import serve, server_parser


class AlignmentService(face_inference_pb2_grpc.FaceAlignmentServiceServicer):
    def __init__(self, weights: Path, device: str):
        """使用旧实现和显式指定的三个检查点，启动后只做推理。"""
        get_nets._WEIGHTS_DIR = weights.resolve()
        self.model = mtcnn.MTCNN(device="cuda:0" if device == "cuda" else device)

    @torch.inference_mode()
    def AlignFaces(self, request, context):
        """保留每个输入的位置，MTCNN 只取旧版排序中的第一张脸。"""
        response = face_pb2.AlignFacesResponse()
        for item in request.images:
            result = response.faces.add()
            source = decode_face_image(item)
            if source is None:
                continue
            _, faces = self.model.align_multi(source, limit=1)
            if faces:
                result.found = True
                result.image.CopyFrom(encode_face_image(faces[0], lossless=request.lossless))
        return response


def main():
    """加载 P/R/O 模型后开始监听。"""
    parser = server_parser("MTCNN 人脸对齐")
    parser.set_defaults(device="cpu")
    args = parser.parse_args()
    serve(face_inference_pb2_grpc.add_FaceAlignmentServiceServicer_to_server,
          AlignmentService(args.weights, args.device), args)


if __name__ == "__main__":
    main()
