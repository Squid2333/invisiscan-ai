"""按旧 save_segs 规则分割人体裁剪图，保持请求中的图像顺序。"""

from pathlib import Path
from threading import Lock

import cv2
import grpc
import numpy as np
from ultralytics import YOLO

from invisiscan.v1 import common_pb2, perception_pb2, post_track_pb2_grpc
from realtime_server import serve, server_parser


def largest_contour(results):
    """使用旧版的整数轮廓面积，面积相同保留最先返回的轮廓。"""
    best, best_area = None, 0.0
    for result in results:
        if result.masks is None or result.masks.xy is None:
            continue
        for polygon in result.masks.xy:
            if polygon is None or len(polygon) < 3:
                continue
            contour = np.asarray(polygon, dtype=np.int32)
            area = cv2.contourArea(contour)
            if area > best_area:
                best, best_area = contour, area
    return best, best_area


class BodySegmentationService(post_track_pb2_grpc.BodySegmentationServiceServicer):
    """常驻 YOLO 模型，单张图和掩码随请求释放。"""

    def __init__(self, weights: Path, device: str):
        """Ultralytics 持有可变预测器，串行访问同一模型实例。"""
        self.model = YOLO(str(weights))
        self.device = device
        self.lock = Lock()

    def SegmentBodies(self, request, context):
        """校验 JPEG，逐张返回最大掩码抠图，无有效轮廓时保留空结果。"""
        conf = request.conf or 0.8
        if not 0 < conf <= 1:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "无效的分割置信度")
        reply = perception_pb2.SegmentBodiesResponse()
        for source in request.images:
            if source.encoding != common_pb2.Image.ENCODING_JPEG or not source.data.startswith(b"\xff\xd8"):
                context.abort(grpc.StatusCode.INVALID_ARGUMENT, "分割服务接受 JPEG 人体裁剪图")
            image = cv2.imdecode(np.frombuffer(source.data, dtype=np.uint8), cv2.IMREAD_COLOR)
            if image is None:
                context.abort(grpc.StatusCode.INVALID_ARGUMENT, "无法解码人体裁剪图")
            with self.lock:
                if not context.is_active():
                    context.abort(grpc.StatusCode.CANCELLED, "分割请求已取消")
                predictions = self.model(image, classes=[0], conf=conf, verbose=False, device=self.device)
                contour, area = largest_contour(predictions)
            result = reply.results.add()
            if contour is None:
                continue
            mask = np.zeros(image.shape[:2], dtype=np.uint8)
            cv2.fillPoly(mask, [contour], 255)
            person = cv2.bitwise_and(image, image, mask=mask)
            ok, data = cv2.imencode(".jpg", person)
            if not ok:
                raise RuntimeError("分割图 JPEG 编码失败")
            height, width = image.shape[:2]
            result.image.CopyFrom(common_pb2.Image(
                encoding=common_pb2.Image.ENCODING_JPEG,
                data=data.tobytes(),
                width=width,
                height=height,
            ))
            result.mask_area = area
        return reply


def main():
    """装载指定模型后启动独立分割服务。"""
    args = server_parser("YOLO11 人体分割服务").parse_args()
    serve(post_track_pb2_grpc.add_BodySegmentationServiceServicer_to_server,
          BodySegmentationService(args.weights, args.device), args)


if __name__ == "__main__":
    main()
