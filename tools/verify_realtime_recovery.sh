#!/usr/bin/env bash
# 在仓库根目录运行。用真实 RTSP 和推理服务验证 SIGKILL 恢复，并保留复跑日志。
set -euo pipefail
umask 077

rtsp_url=${1:?用法: bash tools/verify_realtime_recovery.sh RTSP_URL}
depth_target=${INVISISCAN_DEPTH_TARGET:-unix:///tmp/invisiscan-depth.sock}
detection_target=${INVISISCAN_DETECTION_TARGET:-unix:///tmp/invisiscan-detection.sock}
mkdir -p testdata/realtime-recovery
output=$(mktemp -d testdata/realtime-recovery/run.XXXXXX)
printf '验收目录 %s\n' "$output"
go build -tags libavcodec -o "$output/pipeline" ./go/cmd/pipeline

db=
pid=
# 只清理本次启动的进程和临时 PostgreSQL，保留验收证据。
cleanup() {
    local status=$?
    if [[ -n "$pid" ]]; then
        kill -TERM "$pid" 2>/dev/null || true
        wait "$pid" || true
    fi
    if [[ -n "$db" ]]; then
        docker rm -f "$db" >/dev/null || true
    fi
    if ((status != 0)); then
        printf '验收中断，日志见 %s\n' "$output" >&2
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

db=$(docker run -d --rm -e POSTGRES_PASSWORD=recovery-test \
    -p 127.0.0.1::5432 pgvector/pgvector:pg16)
address=$(docker port "$db" 5432/tcp)
dsn="postgres://postgres:recovery-test@$address/postgres?sslmode=disable"

# 用 TCP 探活，避免误认 PostgreSQL 镜像初始化期间的临时本地服务。
psql_test() {
    docker exec -i "$db" psql -qAt -v ON_ERROR_STOP=1 -U postgres "$@"
}
timeout 30s docker exec "$db" sh -c \
    'until pg_isready -h 127.0.0.1 -U postgres >/dev/null; do sleep 1; done'
psql_test < migrations/0001_init.sql
psql_test < migrations/0003_contract_checks.sql
psql_test <<'SQL'
INSERT INTO locations (name) VALUES ('recovery-test');
INSERT INTO cameras (location_id, name, stream_url, publish_path, width, height, fps)
VALUES (1, 'restarted-camera', 'rtsp://localhost/recovery', 'recovery', 720, 1280, 25),
       (1, 'other-camera', 'rtsp://localhost/other', 'other', 720, 1280, 25);
INSERT INTO events (uuid, camera_id, started_at, track_count)
VALUES (gen_random_uuid(), 2, now(), 1);
INSERT INTO tracks (uuid, event_id, camera_id, tracker_id, started_at, frame_count)
SELECT gen_random_uuid(), id, camera_id, 1, started_at, 1 FROM events WHERE camera_id = 2;
INSERT INTO track_points (track_id, seq, frame_time, bbox_x, bbox_y, bbox_w, bbox_h)
SELECT id, 0, started_at, 0, 0, 10, 10 FROM tracks WHERE camera_id = 2;
SQL

# exec 保证测试发送信号的 PID 就是持有相机锁的 Go 进程。
run_pipeline() {
    export INVISISCAN_DATABASE_URL="$dsn" INVISISCAN_CAMERA_ID=1
    export INVISISCAN_RTSP_URL="$rtsp_url" INVISISCAN_BLOB_ROOT="$output/blobs"
    export INVISISCAN_DEPTH_TARGET="$depth_target" INVISISCAN_DETECTION_TARGET="$detection_target"
    export INVISISCAN_DETECTION_ROI=off INVISISCAN_PERCEPTION_MAX_FPS=8
    exec "$output/pipeline" -live -config config/realtime.yaml "$@"
}

run_pipeline -duration 90s > "$output/before.log" 2>&1 &
pid=$!
# 先等真实 pipeline 提交确认轨迹和裁剪图，命中后才发送 SIGKILL。
ready=f
for ((attempt=0; attempt<120; attempt++)); do
    kill -0 "$pid"
    ready=$(psql_test -c "
        SELECT EXISTS (
            SELECT FROM tracks t JOIN events e ON e.id = t.event_id
            JOIN track_images i ON i.track_id = t.id AND i.kind = 'body'
            WHERE t.camera_id = 1 AND t.status = 'confirmed' AND e.status = 'open'
        )")
    [[ "$ready" != t ]] || break
    sleep 0.25
done
[[ "$ready" == t ]]
[[ "$(psql_test -c 'SELECT pg_try_advisory_lock(1::bigint)')" == f ]]
printf '崩溃前，相机锁由原进程持有\n' | tee "$output/recovery.txt"

kill -KILL "$pid"
crash_status=0
wait "$pid" || crash_status=$?
pid=
[[ "$crash_status" == 137 ]]
released=f
for ((attempt=0; attempt<40; attempt++)); do
    released=$(psql_test -c 'SELECT pg_try_advisory_lock(1::bigint)')
    [[ "$released" != t ]] || break
    sleep 0.25
done
[[ "$released" == t ]]
printf 'SIGKILL 后，相机锁释放\n' | tee -a "$output/recovery.txt"

# 崩溃后记录实际提交的状态，避免把 SIGKILL 前尚未提交的结果算进预期。
psql_test <<'SQL'
CREATE TABLE crashed_tracks AS
    SELECT t.id, (SELECT max(p.frame_time) FROM track_points p WHERE p.track_id = t.id) AS last_point
    FROM tracks t WHERE t.camera_id = 1 AND t.status = 'confirmed';
CREATE TABLE crashed_events AS SELECT id FROM events WHERE camera_id = 1 AND status = 'open';
CREATE TABLE other_camera_before AS
    SELECT to_jsonb(e) AS event, to_jsonb(t) AS track, to_jsonb(p) AS point
    FROM events e JOIN tracks t ON t.event_id = e.id JOIN track_points p ON p.track_id = t.id
    WHERE e.camera_id = 2;
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM crashed_tracks) OR NOT EXISTS (SELECT FROM crashed_events)
       OR EXISTS (SELECT FROM crashed_tracks WHERE last_point IS NULL) THEN
        RAISE EXCEPTION '缺少待恢复的确认轨迹、轨迹点或进行中事件';
    END IF;
END $$;
SQL

run_pipeline -duration 35s > "$output/after.log" 2>&1 &
pid=$!
claimed=f
for ((attempt=0; attempt<40; attempt++)); do
    kill -0 "$pid"
    if rg -q '实时相机已接管' "$output/after.log"; then
        claimed=t
        break
    fi
    sleep 0.25
done
[[ "$claimed" == t ]]
[[ "$(psql_test -c 'SELECT pg_try_advisory_lock(1::bigint)')" == f ]]
printf '重启后，新进程取得相机锁\n' | tee -a "$output/recovery.txt"
wait "$pid"
pid=

psql_test <<'SQL' | tee -a "$output/recovery.txt"
DO $$
BEGIN
    IF EXISTS (
        SELECT FROM crashed_tracks expected LEFT JOIN tracks t ON t.id = expected.id
        WHERE t.status IS DISTINCT FROM 'ended' OR t.end_reason IS DISTINCT FROM 'recovered'
           OR t.ended_at IS DISTINCT FROM expected.last_point
    ) THEN
        RAISE EXCEPTION '原有确认轨迹的恢复状态、原因或结束时间不符';
    END IF;
    IF EXISTS (
        SELECT FROM crashed_events expected LEFT JOIN events e ON e.id = expected.id
        WHERE e.status IS DISTINCT FROM 'closed' OR e.closed_reason IS DISTINCT FROM 'recovered'
           OR e.ended_at IS DISTINCT FROM (SELECT max(t.ended_at) FROM tracks t WHERE t.event_id = e.id)
    ) THEN
        RAISE EXCEPTION '原有事件的恢复状态、原因或结束时间不符';
    END IF;
    IF NOT EXISTS (
        SELECT FROM other_camera_before b
        JOIN events e ON e.camera_id = 2 JOIN tracks t ON t.event_id = e.id
        JOIN track_points p ON p.track_id = t.id
        WHERE (b.event, b.track, b.point) = (to_jsonb(e), to_jsonb(t), to_jsonb(p))
    ) OR (SELECT count(*) FROM events WHERE camera_id = 2) <> 1
      OR (SELECT count(*) FROM tracks WHERE camera_id = 2) <> 1
      OR (SELECT count(*) FROM track_points p JOIN tracks t ON t.id = p.track_id WHERE t.camera_id = 2) <> 1 THEN
        RAISE EXCEPTION '恢复影响到了其他相机';
    END IF;
    IF NOT EXISTS (
        SELECT FROM tracks t JOIN events e ON e.id = t.event_id
        JOIN track_images i ON i.track_id = t.id AND i.kind = 'body'
        WHERE t.camera_id = 1 AND e.id > (SELECT max(id) FROM crashed_events)
    ) THEN
        RAISE EXCEPTION '新进程没有生成新轨迹和裁剪图';
    END IF;
    IF EXISTS (SELECT FROM events WHERE camera_id = 1 AND status = 'open')
       OR EXISTS (SELECT FROM tracks WHERE camera_id = 1 AND status = 'confirmed') THEN
        RAISE EXCEPTION '被测相机仍有悬挂记录';
    END IF;
END $$;
SELECT '恢复事件|' || count(*) FROM crashed_events;
SELECT '恢复轨迹|' || count(*) FROM crashed_tracks;
SELECT '其他相机|事件、轨迹和轨迹点均与恢复前一致';
SELECT '重启后新增人体 JPEG|' || count(*)
FROM track_images i JOIN tracks t ON t.id = i.track_id
WHERE t.camera_id = 1 AND i.kind = 'body' AND t.event_id > (SELECT max(id) FROM crashed_events);
SQL

# 任一环节缺少样本时，保留日志并以失败结束。
python3 - "$output/after.log" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as log:
    report = next(row for row in map(json.loads, log) if row["msg"] == "真实流感知测量结束")
for stage in ("handoff_overhead", "decode", "tracking", "crop", "database_write"):
    print(f'{stage}: {report[stage + "_samples"]} samples, '
          f'mean {report[stage + "_mean_ms"]:.3f} ms, max {report[stage + "_max_ms"]:.3f} ms')
PY
