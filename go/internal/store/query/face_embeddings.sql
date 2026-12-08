-- name: PendingFaceTemplates :many
SELECT ft.id, ft.object_key, COALESCE(fe.attempts, 0)::integer AS attempts
FROM face_templates ft
LEFT JOIN face_embeddings fe ON fe.template_id = ft.id AND fe.model_name = sqlc.arg(model_name)
WHERE ft.active AND ft.deleted_at IS NULL
  AND (fe.template_id IS NULL OR fe.status = 'pending')
ORDER BY ft.id
LIMIT 32;

-- name: SaveFaceEmbedding :exec
INSERT INTO face_embeddings (template_id, model_name, status, embedding, norm, attempts, error)
SELECT ft.id, sqlc.arg(model_name), sqlc.arg(status), sqlc.narg(embedding_text)::text::vector,
       sqlc.narg(norm), sqlc.arg(attempts)::integer + CASE WHEN sqlc.narg(error)::text IS NULL THEN 0 ELSE 1 END,
       sqlc.narg(error)
FROM face_templates ft
WHERE ft.id = sqlc.arg(template_id) AND ft.active AND ft.deleted_at IS NULL
ON CONFLICT (template_id, model_name) DO UPDATE
SET status = EXCLUDED.status, embedding = EXCLUDED.embedding, norm = EXCLUDED.norm,
    attempts = EXCLUDED.attempts, error = EXCLUDED.error
WHERE face_embeddings.status = 'pending' AND face_embeddings.attempts = sqlc.arg(attempts)::integer;
