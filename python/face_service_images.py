"""人脸 RPC 共用的图像编码约定。"""

from io import BytesIO

from PIL import Image, UnidentifiedImageError
from invisiscan.v1 import common_pb2


def decode_face_image(source):
    """按消息声明解码图像，返回 RGB 图或空结果。"""
    encodings = {common_pb2.Image.ENCODING_JPEG: "JPEG", common_pb2.Image.ENCODING_PNG: "PNG"}
    expected = encodings.get(source.encoding)
    if expected is None:
        return None
    try:
        with Image.open(BytesIO(source.data), formats=[expected]) as image:
            if (source.width and image.width != source.width) or (source.height and image.height != source.height):
                return None
            return image.convert("RGB")
    except (UnidentifiedImageError, OSError, Image.DecompressionBombError, ValueError):
        return None


def encode_face_image(image, *, lossless=False):
    """默认写质量 95 JPEG，底库计算可用 PNG 保留对齐后的像素。"""
    encoded = BytesIO()
    if lossless:
        image.save(encoded, format="PNG")
        encoding = common_pb2.Image.ENCODING_PNG
    else:
        image.save(encoded, format="JPEG", quality=95)
        encoding = common_pb2.Image.ENCODING_JPEG
    return common_pb2.Image(encoding=encoding,
                            data=encoded.getvalue(), width=image.width, height=image.height)
