package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Squid2333/invisiscan-ai/go/internal/store/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ErrPostTrackLeaseLost 表示这次认领已经失效，调用方应丢弃迟到的结果。
var ErrPostTrackLeaseLost = errors.New("轨迹后处理租约已失效")

// PostTrackResultError 表示处理器的结果写入失败，事务回滚后可按任务失败处理。
type PostTrackResultError struct{ Err error }

func (e *PostTrackResultError) Error() string { return "写入轨迹后处理结果: " + e.Err.Error() }
func (e *PostTrackResultError) Unwrap() error { return e.Err }

// PostTrackStages 只启用当前 worker 有处理器的阶段。
type PostTrackStages struct {
	Ended, Indoor, ReID bool
}

// PostTrackLease 对应一次认领，同一 worker 重领时也会换标识。
type PostTrackLease struct {
	TrackID  int64
	Status   string
	Attempts int32
	id       string
}

// PostTrackResult 携带下一阶段及该步骤需要一并提交的数据库结果。
type PostTrackResult struct {
	Status             string
	Category           *string
	CategoryConfidence *float32
	CategoryProbs      []byte
	Persist            func(context.Context, *Store) error
	Cleanup            func() // 阶段提交或放弃后清理暂存文件。
}

// ClaimPostTrack 原子领取一条可执行轨迹。没有可领取项时返回 ErrNotFound。
func (s *Store) ClaimPostTrack(ctx context.Context, cameraID int64, stages PostTrackStages,
	workerID string, leaseFor time.Duration) (PostTrackLease, error) {
	id := workerID + "/" + uuid.NewString()
	row, err := s.queries.ClaimPostTrack(ctx, db.ClaimPostTrackParams{
		CameraID: cameraID, ClaimEnded: stages.Ended, ClaimIndoor: stages.Indoor, ClaimReid: stages.ReID,
		LeaseID: id, LeaseFor: postTrackInterval(leaseFor),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return PostTrackLease{}, ErrNotFound
	}
	if err != nil {
		return PostTrackLease{}, fmt.Errorf("认领轨迹后处理任务: %w", err)
	}
	return PostTrackLease{
		TrackID: row.ID, Status: row.Status, Attempts: row.Attempts, id: id,
	}, nil
}

// CompletePostTrack 在同一事务提交阶段结果和轨迹状态。写完结果后仍要确认租约有效。
func (s *Store) CompletePostTrack(ctx context.Context, lease PostTrackLease, result PostTrackResult) error {
	tx, err := s.database.Begin(ctx)
	if err != nil {
		return fmt.Errorf("开始提交轨迹后处理结果: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.queries.WithTx(tx)
	if _, err := q.LockPostTrackResult(ctx, db.LockPostTrackResultParams{
		TrackID: lease.TrackID, ExpectedStatus: lease.Status, LeaseID: lease.id,
	}); errors.Is(err, pgx.ErrNoRows) {
		return ErrPostTrackLeaseLost
	} else if err != nil {
		return fmt.Errorf("锁定待提交的轨迹: %w", err)
	}
	if result.Persist != nil {
		if err := result.Persist(ctx, newStore(tx)); err != nil {
			return &PostTrackResultError{Err: err}
		}
	}
	params := db.CompletePostTrackParams{
		TrackID: lease.TrackID, ExpectedStatus: lease.Status, LeaseID: lease.id,
		NewStatus: result.Status, CategoryProbs: result.CategoryProbs,
	}
	if result.Category != nil {
		params.Category = pgtype.Text{String: *result.Category, Valid: true}
	}
	if result.CategoryConfidence != nil {
		params.CategoryConfidence = pgtype.Float4{Float32: *result.CategoryConfidence, Valid: true}
	}
	n, err := q.CompletePostTrack(ctx, params)
	if err != nil {
		return fmt.Errorf("推进轨迹后处理状态: %w", err)
	}
	if n == 0 {
		return ErrPostTrackLeaseLost
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("提交轨迹后处理事务: %w", err)
	}
	return nil
}

// FailPostTrack 原子记录失败，释放租约并安排下次尝试。
func (s *Store) FailPostTrack(ctx context.Context, lease PostTrackLease, failure error,
	delay time.Duration, maxAttempts int32) error {
	n, err := s.queries.FailPostTrack(ctx, db.FailPostTrackParams{
		TrackID: lease.TrackID, ExpectedStatus: lease.Status, LeaseID: lease.id,
		LastError: failure.Error(), MaxAttempts: maxAttempts, RetryDelay: postTrackInterval(delay),
	})
	if err != nil {
		return fmt.Errorf("记录轨迹后处理失败: %w", err)
	}
	if n == 0 {
		return ErrPostTrackLeaseLost
	}
	return nil
}

// postTrackInterval 以 PostgreSQL 的微秒精度传入固定时长。
func postTrackInterval(duration time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: duration.Microseconds(), Valid: true}
}
