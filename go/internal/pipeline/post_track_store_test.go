package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostTrackStore(t *testing.T) {
	ctx, _, pool := postTrackPostgres(t)
	s := store.New(pool)
	ended := store.PostTrackStages{Ended: true}
	failure := errors.New("处理失败")

	t.Run("并发认领和候选筛选", func(t *testing.T) {
		cameraID := recoveryCamera(t, ctx, pool, "claim-camera")
		target := postTrackEnded(t, ctx, pool, cameraID)
		future := postTrackEnded(t, ctx, pool, cameraID)
		busy := postTrackEnded(t, ctx, pool, cameraID)
		done := postTrackEnded(t, ctx, pool, cameraID)
		indoor := postTrackEnded(t, ctx, pool, cameraID)
		reid := postTrackEnded(t, ctx, pool, cameraID)
		recoveryTrack(t, ctx, s, cameraID)
		postTrackEnded(t, ctx, pool, recoveryCamera(t, ctx, pool, "unowned-camera"))
		postTrackExec(t, ctx, pool, "UPDATE tracks SET next_attempt_at=now()+interval '1 hour' WHERE id=$1", future)
		postTrackExec(t, ctx, pool, "UPDATE tracks SET locked_until=now()+interval '1 hour' WHERE id=$1", busy)
		postTrackExec(t, ctx, pool, "UPDATE tracks SET status='done', category='pass' WHERE id=$1", done)
		postTrackExec(t, ctx, pool, "UPDATE tracks SET status='classified', category='indoor' WHERE id=$1", indoor)
		postTrackExec(t, ctx, pool, "UPDATE tracks SET status='pending_reid', category='outdoor' WHERE id=$1", reid)

		type claim struct {
			lease store.PostTrackLease
			err   error
		}
		start := make(chan struct{})
		results := make(chan claim, 2)
		for _, workerID := range []string{"worker-1", "worker-2"} {
			go func() {
				<-start
				lease, err := s.ClaimPostTrack(ctx, cameraID, ended, workerID, time.Minute)
				results <- claim{lease, err}
			}()
		}
		close(start)
		successes := 0
		for range 2 {
			got := <-results
			switch {
			case got.err == nil && got.lease.TrackID == target:
				successes++
			case errors.Is(got.err, store.ErrNotFound):
			default:
				t.Fatalf("意外认领结果：%+v", got)
			}
		}
		if successes != 1 {
			t.Fatalf("成功认领次数 = %d，期望 1", successes)
		}
		for _, candidate := range []struct {
			stages store.PostTrackStages
			id     int64
		}{{store.PostTrackStages{Indoor: true}, indoor}, {store.PostTrackStages{ReID: true}, reid}} {
			got, err := s.ClaimPostTrack(ctx, cameraID, candidate.stages, "worker", time.Minute)
			if err != nil || got.TrackID != candidate.id {
				t.Fatalf("阶段筛选：%+v，%v", got, err)
			}
		}

		// 被别的事务锁住的轨迹会被跳过，后面的任务仍可被另一个 worker 领取。
		locked, next := postTrackEnded(t, ctx, pool, cameraID), postTrackEnded(t, ctx, pool, cameraID)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "SELECT id FROM tracks WHERE id=$1 FOR UPDATE", locked); err != nil {
			t.Fatal(err)
		}
		got, err := s.ClaimPostTrack(ctx, cameraID, ended, "worker", time.Minute)
		if err != nil || got.TrackID != next {
			t.Fatalf("跳过锁行：%+v，%v", got, err)
		}
	})

	t.Run("事务回滚和过期回写", func(t *testing.T) {
		cameraID := recoveryCamera(t, ctx, pool, "commit-camera")
		id := postTrackEnded(t, ctx, pool, cameraID)
		old := requirePostTrackClaim(t, ctx, s, cameraID, ended, "worker")
		category := "pass"
		image := store.TrackImage{Kind: "seg", Seq: 0, ObjectKey: "tests/post-track/seg.jpg"}
		result := store.PostTrackResult{Status: "done", Category: &category,
			Persist: func(ctx context.Context, tx *store.Store) error {
				if err := tx.InsertTrackImages(ctx, id, []store.TrackImage{image}); err != nil {
					return err
				}
				return failure
			},
		}
		if err := s.CompletePostTrack(ctx, old, result); !errors.Is(err, failure) {
			t.Fatalf("事务错误：%v", err)
		}
		images, err := s.ListTrackImages(ctx, id)
		if err != nil || len(images) != 0 {
			t.Fatalf("回滚后图像登记：%v，%v", images, err)
		}
		postTrackExec(t, ctx, pool, "UPDATE tracks SET locked_until=now() WHERE id=$1", id)
		if err := s.CompletePostTrack(ctx, old, result); !errors.Is(err, store.ErrPostTrackLeaseLost) {
			t.Fatalf("过期结果：%v", err)
		}
		current := requirePostTrackClaim(t, ctx, s, cameraID, ended, "worker")
		if err := s.FailPostTrack(ctx, old, failure, time.Second, 3); !errors.Is(err, store.ErrPostTrackLeaseLost) {
			t.Fatalf("重领后的旧失败结果：%v", err)
		}
		if err := s.CompletePostTrack(ctx, old, result); !errors.Is(err, store.ErrPostTrackLeaseLost) {
			t.Fatalf("重领后的旧成功结果：%v", err)
		}
		result.Persist = func(ctx context.Context, tx *store.Store) error {
			return tx.InsertTrackImages(ctx, id, []store.TrackImage{image})
		}
		if err := s.CompletePostTrack(ctx, current, result); err != nil {
			t.Fatal(err)
		}
		images, err = s.ListTrackImages(ctx, id)
		if err != nil || len(images) != 1 || images[0].ObjectKey != image.ObjectKey {
			t.Fatalf("提交后的图像登记：%v，%v", images, err)
		}
		var status string
		var free bool
		if err := pool.QueryRow(ctx, "SELECT status, locked_by IS NULL AND locked_until IS NULL FROM tracks WHERE id=$1", id).
			Scan(&status, &free); err != nil || status != "done" || !free {
			t.Fatalf("提交后状态=%s，租约已释放=%t，%v", status, free, err)
		}
	})

	t.Run("退避上限和阶段重置", func(t *testing.T) {
		cameraID := recoveryCamera(t, ctx, pool, "retry-camera")
		id := postTrackEnded(t, ctx, pool, cameraID)
		policy := postTrackPolicy{retryBase: time.Second, retryMax: 3 * time.Second, maxAttempts: 4}
		for i, want := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second} {
			lease := requirePostTrackClaim(t, ctx, s, cameraID, ended, "retry")
			delay := policy.retryDelay(lease.Attempts)
			if lease.Attempts != int32(i) || delay != want {
				t.Fatalf("第 %d 次失败：现有次数=%d，延迟=%s，期望 %s", i+1, lease.Attempts, delay, want)
			}
			if err := s.FailPostTrack(ctx, lease, failure, delay, policy.maxAttempts); err != nil {
				t.Fatal(err)
			}
			var status, lastError string
			var attempts int32
			var free bool
			var seconds float64
			err := pool.QueryRow(ctx, `SELECT status, attempts, last_error, locked_by IS NULL AND locked_until IS NULL,
				EXTRACT(epoch FROM next_attempt_at - updated_at)::double precision FROM tracks WHERE id=$1`, id).
				Scan(&status, &attempts, &lastError, &free, &seconds)
			expected := "ended"
			if i+1 == int(policy.maxAttempts) {
				expected = "failed"
			}
			if err != nil || status != expected || attempts != int32(i+1) || lastError != failure.Error() ||
				!free || seconds < want.Seconds()-0.05 || seconds > want.Seconds()+0.05 {
				t.Fatalf("失败状态：%s，次数=%d，错误=%q，已释放=%t，间隔=%f，%v",
					status, attempts, lastError, free, seconds, err)
			}
			if expected == "failed" {
				postTrackExec(t, ctx, pool, "UPDATE tracks SET next_attempt_at=now() WHERE id=$1", id)
			}
			if _, err := s.ClaimPostTrack(ctx, cameraID, ended, "retry", time.Minute); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("等待退避或已失败的轨迹被认领：%v", err)
			}
			postTrackExec(t, ctx, pool, "UPDATE tracks SET next_attempt_at=now() WHERE id=$1", id)
		}

		next := postTrackEnded(t, ctx, pool, cameraID)
		lease := requirePostTrackClaim(t, ctx, s, cameraID, ended, "retry")
		if err := s.FailPostTrack(ctx, lease, failure, time.Second, 4); err != nil {
			t.Fatal(err)
		}
		postTrackExec(t, ctx, pool, "UPDATE tracks SET next_attempt_at=now() WHERE id=$1", next)
		lease = requirePostTrackClaim(t, ctx, s, cameraID, ended, "retry")
		category := "indoor"
		if err := s.CompletePostTrack(ctx, lease, store.PostTrackResult{Status: "classified", Category: &category}); err != nil {
			t.Fatal(err)
		}
		lease = requirePostTrackClaim(t, ctx, s, cameraID, store.PostTrackStages{Indoor: true}, "retry")
		var cleared bool
		err := pool.QueryRow(ctx, "SELECT last_error IS NULL FROM tracks WHERE id=$1", next).Scan(&cleared)
		if err != nil || !cleared || lease.TrackID != next || lease.Attempts != 0 {
			t.Fatalf("新阶段未重置重试信息：%+v，%t，%v", lease, cleared, err)
		}
	})
}

func postTrackPostgres(t *testing.T) (context.Context, string, *pgxpool.Pool) {
	t.Helper()
	if os.Getenv("INVISISCAN_TESTCONTAINERS") != "1" {
		t.Skip("设 INVISISCAN_TESTCONTAINERS=1 运行轨迹后处理 PostgreSQL 验收")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	dsn, pool := startRecoveryPostgres(t, ctx, root)
	return ctx, dsn.String(), pool
}

func postTrackEnded(t *testing.T, ctx context.Context, pool *pgxpool.Pool, cameraID int64) int64 {
	t.Helper()
	s := store.New(pool)
	track := recoveryTrack(t, ctx, s, cameraID)
	ok, err := s.EndTrack(ctx, track.TrackID, "confirmed", "lost", time.Now().UTC())
	if err != nil || !ok {
		t.Fatalf("结束测试轨迹：%t，%v", ok, err)
	}
	return track.TrackID
}

func postTrackExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func requirePostTrackClaim(t *testing.T, ctx context.Context, s *store.Store, cameraID int64,
	stages store.PostTrackStages, workerID string) store.PostTrackLease {
	t.Helper()
	lease, err := s.ClaimPostTrack(ctx, cameraID, stages, workerID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return lease
}
