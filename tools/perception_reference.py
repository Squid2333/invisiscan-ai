"""从保留的 RGBsort.py 提取原算法入口，供离线回放生成参考结果。"""

import ast
from importlib.util import module_from_spec, spec_from_file_location
from pathlib import Path
import sys

import cv2
import numpy as np
import torch
from torch.nn import functional as F
from ultralytics import YOLO
from ultralytics.engine.results import Boxes
from ultralytics.trackers.bot_sort import ReID
from ultralytics.trackers.utils.gmc import GMC


def legacy_functions(root: Path):
    """只载入旧过滤函数，避开旧入口导入时的数据库和采集逻辑。"""
    namespace = {"torch": torch, "np": np, "F": F}
    for filename, names in (
        ("sort.py", {"compute_iou_single", "dynamic_nms", "extract_mask_depths_gpu_iqr"}),
        ("RGBsort.py", {"extract_box_depths_iqr", "_build_depth_keep_mask", "filter_rgb_candidates"}),
    ):
        path = root / filename
        tree = ast.parse(path.read_text())
        nodes = [node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name in names]
        if {node.name for node in nodes} != names:
            raise RuntimeError(f"旧版函数已变更：{path}")
        exec(compile(ast.Module(body=nodes, type_ignores=[]), str(path), "exec"), namespace)
    return namespace


def load_legacy_vda(root: Path, device: str):
    """在独立模块名下导入保留的 VDA，便于同进程与移植版本对照。"""
    folder = root / "video_depth_anything"
    sys.path.append(str(root))
    spec = spec_from_file_location("legacy_vda", folder / "__init__.py", submodule_search_locations=[str(folder)])
    module = module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    from legacy_vda.video_depth_stream import VideoDepthAnything

    if device == "cpu":
        from legacy_vda.motion_module import motion_module

        motion_module.XFORMERS_AVAILABLE = False
    return VideoDepthAnything


class LegacyReference:
    """按旧入口顺序回放同一组 BGR 帧，重置点重建 VDA、ROI 和 GMC。"""

    def __init__(self, root: Path, depth_weights: Path, detector_weights: Path, device: str, roi):
        """初始化旧模型，首次收到帧时再建立 VDA 缓存。"""
        self.device = device
        self.roi = roi
        self.vda_class = load_legacy_vda(root, device)
        self.legacy = legacy_functions(root)
        self.weights = torch.load(depth_weights, map_location="cpu", weights_only=True)
        self.detector = YOLO(str(detector_weights))
        model = self.detector.model
        model.fuse = lambda *args, **kwargs: model
        model.half().to(device)
        self.reid = ReID(str(detector_weights))
        self.gmc = GMC(method="sparseOptFlow")
        self.depth_model = None

    def detect(self, rgb):
        """保留旧检测入口的颜色格式、类别和阈值。"""
        return self.detector(rgb, device=self.device, classes=[0], conf=0.05, iou=0.80, verbose=False)[0]

    def infer(self, frame, seed: int, invalidate_roi: bool):
        """返回旧版各阶段数组，首帧按旧逻辑只用于预热。"""
        height, width = frame.shape[:2]
        bgr = frame
        if max(height, width) > 960:
            scale = 960 / max(height, width)
            bgr = cv2.resize(frame, (int(width * scale), int(height * scale)), interpolation=cv2.INTER_LINEAR)
        rgb = cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB)
        if self.depth_model is None:
            self.depth_model = self.vda_class(encoder="vits", features=64, out_channels=[48, 96, 192, 384])
            self.depth_model.load_state_dict(self.weights)
            self.depth_model.to(self.device).eval()
            self.last_roi = None
            self.gmc.reset_params()
            for _ in range(2):
                self.depth_model.infer_video_depth_one(rgb, 384, self.device, fp32=self.device == "cpu")
            self.detect(rgb)
            return {"warmup": True}

        depth = self.depth_model.infer_video_depth_one(rgb, 384, self.device, fp32=self.device == "cpu")
        depth_for_filter = depth.copy() if invalidate_roi else depth
        roi_valid = False
        infer_h, infer_w = bgr.shape[:2]
        if self.roi is not None:
            x1, y1, x2, y2 = self.roi
            scale_w, scale_h = width / infer_w, height / infer_h
            x1, x2 = max(0, min(int(x1 / scale_w), infer_w - 1)), max(0, min(int(x2 / scale_w), infer_w))
            y1, y2 = max(0, min(int(y1 / scale_h), infer_h - 1)), max(0, min(int(y2 / scale_h), infer_h))
            patch = depth_for_filter[y1:y2, x1:x2]
            if invalidate_roi:
                patch[:] = np.nan
            finite = patch[np.isfinite(patch)]
            if finite.size:
                self.last_roi = float(np.percentile(finite, 50.0))
                roi_valid = True

        gate = (self.last_roi if self.last_roi is not None else 2.5) + 0.4
        candidates = self.detect(rgb)
        boxes = candidates.boxes.xyxy
        tensor = torch.from_numpy(depth_for_filter).to(self.device).float()
        torch.manual_seed(seed)
        filtered, scores, selected_depths, indices = self.legacy["filter_rgb_candidates"](
            candidates, tensor, gate, "ge", 0.3, 0.6, 0.7
        )
        torch.manual_seed(seed)
        masks = candidates.masks.data if candidates.masks is not None else None
        if masks is None:
            depths = self.legacy["extract_box_depths_iqr"](tensor, boxes)
        else:
            resized = F.interpolate(tensor[None, None], size=masks.shape[-2:], mode="bilinear", align_corners=False)[0, 0]
            depths = self.legacy["extract_mask_depths_gpu_iqr"](candidates, resized)

        tracker_data = np.column_stack([
            filtered.cpu().numpy(), scores.cpu().numpy(), np.zeros(len(scores), dtype=np.float32)
        ]).astype(np.float32)
        tracker_boxes = Boxes(tracker_data, (infer_h, infer_w))
        high = tracker_boxes[tracker_boxes.conf >= 0.1]
        vectors = np.full((len(scores), 512), np.nan, dtype=np.float32)
        if len(high):
            xywh = np.column_stack([high.xywh, np.arange(len(high))])
            vectors[tracker_boxes.conf >= 0.1] = self.reid(bgr, xywh)
        try:
            warp = self.gmc.apply(bgr, high.xyxy)
        except (cv2.error, TypeError):
            # 旧跟踪器在 OpenCV 抛错或仿射估计为空时回退到单位矩阵。
            warp = np.eye(2, 3)
        return dict(
            warmup=False, bgr=bgr, depth=depth, boxes=boxes.cpu().numpy(),
            scores=candidates.boxes.conf.cpu().numpy(),
            masks=masks.cpu().numpy() if masks is not None else None,
            roi_valid=roi_valid, gate=gate, candidate_depths=depths, kept_indices=indices.cpu().numpy(),
            kept_boxes=filtered.cpu().numpy(), kept_scores=scores.cpu().numpy(),
            kept_depths=selected_depths.cpu().numpy(), reid=vectors, gmc=warp,
        )
