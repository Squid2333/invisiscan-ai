"""在空的隔离数据库上回放旧库导入，使用真实人脸端点检验入库向量。"""

from argparse import ArgumentParser
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from io import BytesIO
import json
import math
import os
from pathlib import Path
import sys
from threading import Thread
from unittest.mock import patch
from uuid import UUID

import boto3
from botocore.config import Config
import grpc
from PIL import Image
import psycopg
import pymysql

from invisiscan.v1 import face_inference_pb2_grpc
import migrate_faces


class TestBucket(BaseHTTPRequestHandler):
    """只实现迁移需要的条件写和读取，检查复跑时没有覆盖原图。"""

    def do_PUT(self):
        data = self.rfile.read(int(self.headers["Content-Length"]))
        assert self.headers["If-None-Match"] == "*"
        if self.path in self.server.objects:
            self.send_error(412)
            return
        self.server.objects[self.path] = data
        self.send_response(200)
        self.end_headers()

    def do_GET(self):
        data = self.server.objects[self.path]
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, format, *args):
        pass


def load_fixtures(args):
    """用隔离管理员帐号准备样本，迁移时改用只有 SELECT 的账号。"""
    rows = json.loads(args.reference.read_text(encoding="utf-8"))
    assert len(rows) == 20
    photos = [(args.images / row["file"]).read_bytes() for row in rows]
    with BytesIO() as buffer:
        Image.new("RGB", (112, 112)).save(buffer, "JPEG")
        photos.append(buffer.getvalue())
    account = os.environ["LEGACY_MYSQL_USER"]
    password = os.environ["LEGACY_MYSQL_PASSWORD"]
    old = pymysql.connect(host=os.environ["LEGACY_MYSQL_HOST"], port=int(os.environ["LEGACY_MYSQL_PORT"]),
                          user="root", password=os.environ["TEST_MYSQL_ROOT_PASSWORD"],
                          database=os.environ["LEGACY_MYSQL_DATABASE"], charset="utf8mb4", autocommit=True)
    with old, old.cursor() as cursor:
        cursor.execute("CREATE TABLE users (id INT PRIMARY KEY, name VARCHAR(100))")
        cursor.execute("""CREATE TABLE pictures (id INT PRIMARY KEY, user_id INT, name VARCHAR(100),
            face_image LONGBLOB, score VARCHAR(100))""")
        cursor.execute("INSERT INTO users VALUES (7, '登记人员')")
        cursor.executemany("INSERT INTO pictures VALUES (%s,%s,%s,%s,%s)", [
            (index, 7 if index in (1, 2) else None,
             "陌生人12345678-1234-5678-1234-567812345678" if index == 3 else "原姓名",
             photo, "0.42" if index == 1 else "不可解析") for index, photo in enumerate(photos, 1)
        ])
        cursor.execute("CREATE USER %s@'%%' IDENTIFIED BY %s", (account, password))
        cursor.execute("GRANT SELECT ON *.* TO %s@'%%'", (account,))
    return rows, photos


def verify_db(db, objects, rows, photos):
    """逐张核对旧向量相似度，并核查身份映射、原图和失败原因。"""
    result = db.execute("""SELECT ft.legacy_picture_id, ft.id, s.id, s.uuid, s.name, s.external_id,
        ft.quality, ft.object_key, fe.status, fe.embedding::text, fe.error
        FROM face_templates ft JOIN subjects s ON s.id = ft.subject_id
        JOIN face_embeddings fe ON fe.template_id = ft.id ORDER BY ft.legacy_picture_id""").fetchall()
    assert len(result) == 21
    assert result[0][2] == result[1][2] and result[0][5] == "7"
    assert math.isclose(result[0][6], 0.42, abs_tol=1e-6) and result[1][6] is None
    assert result[2][3] == UUID("12345678-1234-5678-1234-567812345678") and result[2][4] is None
    assert result[3][4] == "原姓名"
    assert result[-1][8] == "failed" and "未找到可对齐的人脸" in result[-1][10]
    metrics = []
    for index, template_id, subject_id, _, _, _, _, key, status, data, _ in result:
        assert template_id % 2 == 1 and subject_id % 2 == 1
        assert objects[f"/templates/{key}"] == photos[index - 1]
        if status == "ready":
            metrics.append(vector_similarity(data, rows[index - 1]["vector"]))
    assert len(metrics) == 20 and min(metrics) > 0.995
    return min(metrics)


def vector_similarity(data, old):
    """对照从 PostgreSQL 读回的向量和旧入口同图向量。"""
    vector = json.loads(data)
    assert len(vector) == len(old) == 512
    return sum(a * b for a, b in zip(vector, old)) / math.sqrt(sum(a * a for a in vector) * sum(b * b for b in old))


def verify_snapshot(args, db, server):
    """用旧 MySQL 抽样快照走实际入库方法，在隔离库核对原图与 20 条向量。"""
    metadata = json.loads((args.images / "metadata.json").read_text(encoding="utf-8"))
    reference = json.loads(args.reference.read_text(encoding="utf-8"))
    assert len(reference) == 20
    client = boto3.client("s3", endpoint_url=f"http://127.0.0.1:{server.server_port}",
                          config=Config(s3={"addressing_style": "path"}))
    options = [("grpc.max_send_message_length", migrate_faces.MAX_MESSAGE_BYTES)]
    model = "adaface_ir50_ms1mv2"
    metrics = []
    with grpc.insecure_channel(args.alignment, options=options) as align_channel, \
            grpc.insecure_channel(args.embedding, options=options) as embed_channel:
        alignment = face_inference_pb2_grpc.FaceAlignmentServiceStub(align_channel)
        embedding = face_inference_pb2_grpc.FaceEmbeddingServiceStub(embed_channel)
        for baseline in reference:
            name = baseline["file"]
            row = metadata[name]
            row["face_image"] = (args.images / name).read_bytes()
            status = migrate_faces.migrate_row(db, client, "templates", row, alignment, embedding, model)
            assert status == "ready", f"旧图片 {row['id']} 的迁移状态为 {status}"
            key, data = db.execute("""SELECT ft.object_key, fe.embedding::text FROM face_templates ft
                JOIN face_embeddings fe ON fe.template_id = ft.id AND fe.model_name = %s
                WHERE ft.legacy_picture_id = %s AND fe.status = 'ready'""", (model, row["id"])).fetchone()
            assert server.objects[f"/templates/{key}"] == row["face_image"]
            metrics.append(vector_similarity(data, baseline["vector"]))
    assert len(metrics) == 20
    print(f"实际旧库抽样 20 张，最低入库特征余弦相似度 {min(metrics):.8f}")
    assert min(metrics) > 0.995


def main():
    """创建试验数据，模拟对象写完后的中断，再重复调用正式的导入入口。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("--images", type=Path, required=True)
    parser.add_argument("--reference", type=Path, required=True)
    parser.add_argument("--alignment", required=True)
    parser.add_argument("--embedding", required=True)
    parser.add_argument("--snapshot", action="store_true", help="使用从实际旧库抽取的私有快照")
    args = parser.parse_args()
    original = migrate_faces.save_original

    def interrupt_after_upload(*upload_args):
        original(*upload_args)
        raise InterruptedError("模拟对象已写、数据库尚未提交")

    with psycopg.connect(os.environ["INVISISCAN_DATABASE_URL"], autocommit=True) as db, \
            ThreadingHTTPServer(("127.0.0.1", 0), TestBucket) as server:
        assert db.execute("SELECT count(*) FROM subjects").fetchone()[0] == 0
        server.objects = {}
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        cli = ["migrate_faces.py", "--bucket", "templates", "--s3-path-style",
               "--s3-endpoint", f"http://127.0.0.1:{server.server_port}",
               "--alignment", args.alignment, "--embedding", args.embedding]
        try:
            if args.snapshot:
                verify_snapshot(args, db, server)
                return
            rows, photos = load_fixtures(args)
            with patch.object(sys, "argv", cli):
                with patch.object(migrate_faces, "save_original", interrupt_after_upload):
                    try:
                        migrate_faces.main()
                    except InterruptedError:
                        pass
                    else:
                        raise AssertionError("中断未生效")
                assert len(server.objects) == 1 and db.execute("SELECT count(*) FROM subjects").fetchone()[0] == 0
                migrate_faces.main()
                migrate_faces.main()
                score = verify_db(db, server.objects, rows, photos)
                assert len(server.objects) == 21
                assert db.execute("SELECT count(*) FROM subjects").fetchone()[0] == 20
        finally:
            server.shutdown()
            thread.join()
    print(f"隔离迁移通过，20 张入库特征最低相似度 {score:.8f}")


if __name__ == "__main__":
    main()
