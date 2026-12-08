"""从只读旧 MySQL 导入人脸模板，在主机 A 保存指定模型的特征。"""

from argparse import ArgumentParser
from contextlib import closing
from io import BytesIO
import math
import os
from uuid import UUID, NAMESPACE_URL, uuid5

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError
import grpc
from PIL import Image, UnidentifiedImageError
import psycopg
import pymysql

from invisiscan.v1 import common_pb2, face_inference_pb2_grpc, face_pb2


# 迁移中断时，从同一旧库 ID 重建相同的 UUID 和对象键。
NAMESPACE = uuid5(NAMESPACE_URL, "https://github.com/Squid2333/invisiscan-ai/legacy/laboratory")
MAX_MESSAGE_BYTES = 16 << 20


def open_legacy_database():
    """从部署环境取旧库连接，调用方在读取前开启只读事务。"""
    return pymysql.connect(host=os.environ["LEGACY_MYSQL_HOST"], port=int(os.getenv("LEGACY_MYSQL_PORT", "3306")),
                           user=os.environ["LEGACY_MYSQL_USER"], password=os.environ["LEGACY_MYSQL_PASSWORD"],
                           database=os.getenv("LEGACY_MYSQL_DATABASE", "laboratory"), charset="utf8mb4",
                           connect_timeout=10, read_timeout=30, cursorclass=pymysql.cursors.SSDictCursor)


def identity(row):
    """把旧用户映射到同一身份，保留旧陌生人名中可解析的 UUID。"""
    if row["user_id"] is not None:
        external_id = str(row["user_id"])
        return uuid5(NAMESPACE, f"user/{external_id}"), row["user_name"], "known", external_id
    name = row["picture_name"]
    prefix = "陌生人"
    if name and name.startswith(prefix):
        try:
            return UUID(name[len(prefix):]), None, "unknown", None
        except ValueError:
            pass
    return uuid5(NAMESPACE, f"stranger/{row['id']}"), name, "unknown", None


def quality_score(value):
    """将旧 score 转为可保存的有限 float32，无法解析的分数保留为空。"""
    try:
        score = float(value)
    except (TypeError, ValueError, OverflowError):
        return None
    if math.isfinite(score) and abs(score) <= 3.4028234663852886e38:
        return score
    return None


def embedding_for(data, alignment, embedding, model):
    """按旧顺序取得特征。无法解码或无人脸保留原图，推理服务错误留给复跑。"""
    try:
        with Image.open(BytesIO(data), formats=["JPEG", "PNG"]) as image:
            encoding = getattr(common_pb2.Image, f"ENCODING_{image.format}")
            source = common_pb2.Image(encoding=encoding, width=image.width, height=image.height, data=data)
    except (UnidentifiedImageError, OSError, Image.DecompressionBombError, ValueError):
        return None, "无法解码模板图片"
    request = face_pb2.AlignFacesRequest(images=[source], lossless=True)
    if request.ByteSize() > MAX_MESSAGE_BYTES:
        return None, "模板对齐请求超过消息大小上限"
    aligned, = alignment.AlignFaces(request, timeout=30).faces
    if not aligned.found:
        return None, "模板中未找到可对齐的人脸"
    if aligned.image.encoding != common_pb2.Image.ENCODING_PNG:
        raise RuntimeError("对齐服务未返回请求的无损 PNG")
    features = embedding.EmbedFaces(face_pb2.EmbedFacesRequest(faces=[aligned.image]), timeout=30)
    if features.model != model:
        raise RuntimeError(f"特征模型不匹配，期望 {model!r}，返回 {features.model!r}")
    result, = features.embeddings
    if not result.ok:
        return None, "模板特征提取失败"
    return result, None


def save_original(s3, bucket, key, data):
    """只创建尚不存在的对象，复跑时确认同键字节一致。"""
    content_type = "image/png" if data.startswith(b"\x89PNG\r\n\x1a\n") else "image/jpeg"
    try:
        s3.put_object(Bucket=bucket, Key=key, Body=data, ContentType=content_type, IfNoneMatch="*")
    except ClientError as error:
        if error.response["ResponseMetadata"]["HTTPStatusCode"] not in (409, 412):
            raise
        with closing(s3.get_object(Bucket=bucket, Key=key)["Body"]) as existing:
            if existing.read(len(data) + 1) != data:
                raise RuntimeError(f"同一模板对象键已经保存不同内容 {key!r}") from error


def migrate_row(db, s3, bucket, row, alignment, embedding, model):
    """每张图独立提交，完整原图已经写入对象桶后才提交三个数据库记录。"""
    previous = db.execute("""SELECT fe.status FROM face_templates ft
        JOIN face_embeddings fe ON fe.template_id = ft.id AND fe.model_name = %s
        WHERE ft.legacy_picture_id = %s""", (model, row["id"])).fetchone()
    if previous and previous[0] in ("ready", "failed"):
        return "skipped"
    data = row["face_image"]
    feature, error = embedding_for(data, alignment, embedding, model)
    subject_uuid, name, kind, external_id = identity(row)
    template_uuid = uuid5(NAMESPACE, f"picture/{row['id']}")
    with db.transaction():
        db.execute("""INSERT INTO subjects (uuid, name, kind, external_id) VALUES (%s, %s, %s, %s)
            ON CONFLICT DO NOTHING""", (subject_uuid, name, kind, external_id))
        if external_id is None:
            subject = db.execute("SELECT id, uuid FROM subjects WHERE uuid = %s", (subject_uuid,)).fetchone()
        else:
            subject = db.execute("SELECT id, uuid FROM subjects WHERE external_id = %s", (external_id,)).fetchone()
        subject_id, persisted_uuid = subject
        key = f"subjects/{persisted_uuid}/{template_uuid}.jpg"
        entry = db.execute("""INSERT INTO face_templates
            (uuid, subject_id, quality, object_key, source, legacy_picture_id)
            VALUES (%s, %s, %s, %s, 'legacy_import', %s)
            ON CONFLICT (legacy_picture_id) DO NOTHING RETURNING id, object_key""",
            (template_uuid, subject_id, quality_score(row["score"]), key, row["id"])).fetchone()
        if entry is None:
            entry = db.execute("SELECT id, object_key FROM face_templates WHERE legacy_picture_id = %s",
                               (row["id"],)).fetchone()
        template_id, key = entry
        save_original(s3, bucket, key, data)
        vector = None if feature is None else "[" + ",".join(map(str, feature.vector)) + "]"
        status = "failed" if feature is None else "ready"
        db.execute("""INSERT INTO face_embeddings (template_id, model_name, status, embedding, norm, error)
            VALUES (%s, %s, %s, %s::vector, %s, %s)
            ON CONFLICT (template_id, model_name) DO UPDATE SET status=EXCLUDED.status,
                embedding=EXCLUDED.embedding, norm=EXCLUDED.norm, error=EXCLUDED.error
            WHERE face_embeddings.status='pending'""",
            (template_id, model, status, vector, None if feature is None else feature.norm, error))
    return status


def main():
    """按旧图片 ID 顺序流式读取，可用起点和数量限制控制迁移批次。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("--bucket", required=True)
    parser.add_argument("--s3-endpoint")
    parser.add_argument("--s3-path-style", action="store_true")
    parser.add_argument("--model", default="adaface_ir50_ms1mv2")
    parser.add_argument("--alignment", default="unix:///tmp/invisiscan-align.sock")
    parser.add_argument("--embedding", default="unix:///tmp/invisiscan-face-embed.sock")
    parser.add_argument("--after-id", type=int, default=0)
    parser.add_argument("--limit", type=int)
    args = parser.parse_args()
    if args.after_id < 0 or (args.limit is not None and args.limit <= 0):
        parser.error("起始 ID 必须非负，数量必须大于零")
    s3 = boto3.client("s3", endpoint_url=args.s3_endpoint, config=Config(
        retries={"total_max_attempts": 1}, s3={"addressing_style": "path" if args.s3_path_style else "auto"},
    ))
    options = [("grpc.max_send_message_length", MAX_MESSAGE_BYTES)]
    totals = {"ready": 0, "failed": 0, "skipped": 0}
    with open_legacy_database() as old, old.cursor() as cursor, \
            psycopg.connect(os.environ["INVISISCAN_DATABASE_URL"], autocommit=True) as db, \
            grpc.insecure_channel(args.alignment, options=options) as alignment_channel, \
            grpc.insecure_channel(args.embedding, options=options) as embedding_channel:
        cursor.execute("START TRANSACTION READ ONLY")
        query = """SELECT p.id, p.user_id, p.name AS picture_name, u.name AS user_name, p.face_image, p.score
            FROM pictures p LEFT JOIN users u ON p.user_id = u.id WHERE p.id > %s ORDER BY p.id"""
        if args.limit is None:
            cursor.execute(query, (args.after_id,))
        else:
            cursor.execute(query + " LIMIT %s", (args.after_id, args.limit))
        alignment = face_inference_pb2_grpc.FaceAlignmentServiceStub(alignment_channel)
        embedding = face_inference_pb2_grpc.FaceEmbeddingServiceStub(embedding_channel)
        for item in cursor:
            result = migrate_row(db, s3, args.bucket, item, alignment, embedding, args.model)
            totals[result] += 1
    print(" ".join(f"{name}={count}" for name, count in totals.items()))


if __name__ == "__main__":
    main()
