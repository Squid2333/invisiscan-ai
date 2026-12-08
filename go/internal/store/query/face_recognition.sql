-- name: FaceRecognitionTrack :one
SELECT t.id, t.uuid, t.camera_id, t.event_id, t.started_at, c.location_id
FROM tracks t JOIN cameras c ON c.id = t.camera_id
WHERE t.id = $1;

-- name: RecognitionFaceTemplates :many
SELECT ft.id AS template_id, ft.subject_id, fe.embedding::text AS vector_text
FROM face_templates ft
JOIN subjects s ON s.id = ft.subject_id AND s.active AND s.deleted_at IS NULL AND s.merged_into IS NULL
JOIN face_embeddings fe ON fe.template_id = ft.id AND fe.model_name = $1 AND fe.status = 'ready'
WHERE ft.active AND ft.deleted_at IS NULL
ORDER BY ft.id;

-- name: EnrollFaceSubject :one
INSERT INTO subjects (uuid, kind) VALUES ($1, 'unknown') RETURNING id;

-- name: EnrollFaceTemplate :one
INSERT INTO face_templates (uuid, subject_id, quality, object_key, source, source_track_id)
VALUES ($1, $2, $3, $4, 'auto_enroll', $5) RETURNING id;

-- name: InsertEnrolledFaceEmbedding :exec
INSERT INTO face_embeddings (template_id, model_name, status, embedding, norm)
VALUES (sqlc.arg(template_id), sqlc.arg(model_name), 'ready', sqlc.arg(vector_text)::text::vector, sqlc.arg(norm));

-- name: LockDomainEventOrder :exec
SELECT pg_advisory_xact_lock(hashtextextended('invisiscan:domain_events', 0));

-- name: InsertDomainEvent :exec
INSERT INTO domain_events (type, aggregate_uuid, payload)
VALUES ($1, $2, $3);
