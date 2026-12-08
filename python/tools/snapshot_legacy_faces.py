"""从旧 MySQL 只读抽样，留在本机私有目录供同图验收。"""

from argparse import ArgumentParser
import json
from pathlib import Path

from migrate_faces import open_legacy_database


def main():
    """先抽取候选 ID，再读取对应的 BLOB，整个过程使用只读事务。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--count", type=int, default=40)
    args = parser.parse_args()
    if args.count < 20:
        parser.error("至少抽取 20 个候选，才能建立逐张验收基线")
    args.output.mkdir(mode=0o700, parents=False, exist_ok=False)
    records = {}
    with open_legacy_database() as old, old.cursor() as cursor:
        cursor.execute("START TRANSACTION READ ONLY")
        cursor.execute("""SELECT p.id, p.user_id, p.name AS picture_name, u.name AS user_name, p.face_image, p.score
            FROM (SELECT id FROM pictures ORDER BY RAND() LIMIT %s) AS sample
            JOIN pictures p ON p.id = sample.id LEFT JOIN users u ON u.id = p.user_id
            ORDER BY p.id""", (args.count,))
        for row in cursor:
            data = row.pop("face_image")
            if not data:
                continue
            name = f"{row['id']}.jpg"
            (args.output / name).write_bytes(data)
            records[name] = row
    (args.output / "metadata.json").write_text(json.dumps(records, ensure_ascii=False, default=str), encoding="utf-8")
    print(f"旧库只读抽样已完成，共 {len(records)} 张含原始图像的候选")


if __name__ == "__main__":
    main()
