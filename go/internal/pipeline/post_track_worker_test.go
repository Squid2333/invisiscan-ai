package pipeline

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostTrackWorker(t *testing.T) {
	ctx, dsn, pool := postTrackPostgres(t)
	s := store.New(pool)
	t.Run("启动扫描和漏通知", func(t *testing.T) {
		camera := recoveryCamera(t, ctx, pool, "post-track-worker")
		reid := postTrackEnded(t, ctx, pool, camera)
		postTrackExec(t, ctx, pool, "UPDATE tracks SET status='pending_reid', category='outdoor' WHERE id=$1", reid)
		initial := postTrackEnded(t, ctx, pool, camera)
		if err := newPostTrackWorker(s, camera, "disabled", postTrackOptions{}).run(ctx); err != nil {
			t.Fatal(err)
		}
		requireTrackStatus(t, ctx, pool, initial, "ended")
		options := postTrackOptions{policy: testPostTrackPolicy(), handlers: map[string]postTrackHandler{
			"ended": func(_ context.Context, lease store.PostTrackLease) (store.PostTrackResult, error) {
				if lease.Attempts == 0 {
					return store.PostTrackResult{}, errors.New("第一次失败")
				}
				if lease.Attempts == 1 {
					return store.PostTrackResult{Persist: func(context.Context, *store.Store) error {
						return errors.New("结果写入失败")
					}}, nil
				}
				category := "indoor"
				return store.PostTrackResult{Status: "classified", Category: &category}, nil
			},
			"classified": func(_ context.Context, lease store.PostTrackLease) (store.PostTrackResult, error) {
				if lease.Attempts != 0 {
					return store.PostTrackResult{}, fmt.Errorf("新阶段继承了 %d 次旧失败", lease.Attempts)
				}
				return store.PostTrackResult{Status: "identified"}, nil
			},
			"pending_reid": func(context.Context, store.PostTrackLease) (store.PostTrackResult, error) {
				return store.PostTrackResult{Status: "identified"}, nil
			},
		}}
		worker := newPostTrackWorker(s, camera, "worker", options)
		run, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- worker.run(run) }()
		defer func() {
			stop()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		requireTrackStatus(t, ctx, pool, initial, "identified")
		// 这条轨迹在 worker 启动之后才落库，且没有发唤醒通知。
		late := postTrackEnded(t, ctx, pool, camera)
		requireTrackStatus(t, ctx, pool, late, "identified")
		requireTrackStatus(t, ctx, pool, reid, "pending_reid")
	})

	t.Run("实时结束唤醒和启动恢复", func(t *testing.T) {
		camera := recoveryCamera(t, ctx, pool, "post-track-live")
		recovered := recoveryTrack(t, ctx, s, camera)
		otherCamera := recoveryCamera(t, ctx, pool, "post-track-live-other")
		other := postTrackEnded(t, ctx, pool, otherCamera)
		otherConfirmed := recoveryTrack(t, ctx, s, otherCamera)
		options := postTrackOptions{policy: testPostTrackPolicy(), handlers: map[string]postTrackHandler{
			"ended": func(context.Context, store.PostTrackLease) (store.PostTrackResult, error) {
				category := "pass"
				return store.PostTrackResult{Status: "done", Category: &category}, nil
			},
		}}
		// 一小时扫描间隔保证测试中的正常结束只能由通知触发。
		options.policy.scanEvery = time.Hour
		cfg := scriptedConfig(dsn, camera, t.TempDir(), 2)
		one := []*pb.Detection{personResult(12.75, .95, 2, []float32{1, 0})}
		frames := [][]*pb.Detection{one, one, one, nil, nil, nil}
		var normalID int64
		runScriptedFSM(t, ctx, cfg, frames, options, func(seq uint64) {
			switch seq {
			case 1:
				requireTrackStatus(t, ctx, pool, recovered.TrackID, "done")
			case 6:
				if err := pool.QueryRow(ctx, "SELECT id FROM tracks WHERE camera_id=$1 AND id<>$2",
					camera, recovered.TrackID).Scan(&normalID); err != nil {
					t.Fatal(err)
				}
				requireTrackStatus(t, ctx, pool, normalID, "done")
			}
		})
		for id, reason := range map[int64]string{recovered.TrackID: "recovered", normalID: "lost"} {
			track, err := s.GetTrack(ctx, id)
			if err != nil || track.EndReason == nil || *track.EndReason != reason {
				t.Fatalf("轨迹 %d 的结束原因应为 %s：%+v，%v", id, reason, track, err)
			}
		}
		requireTrackStatus(t, ctx, pool, other, "ended")
		requireTrackStatus(t, ctx, pool, otherConfirmed.TrackID, "confirmed")
	})
}

func testPostTrackPolicy() postTrackPolicy {
	return postTrackPolicy{leaseFor: time.Second, scanEvery: 15 * time.Millisecond, retryBase: 20 * time.Millisecond,
		retryMax: 80 * time.Millisecond, maxAttempts: 4}
}

func requireTrackStatus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id int64, expected string) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var status string
		err := pool.QueryRow(wait, "SELECT status FROM tracks WHERE id=$1", id).Scan(&status)
		if err != nil {
			t.Fatalf("查询轨迹 %d 状态：%v", id, err)
		}
		if status == expected {
			return
		}
		select {
		case <-wait.Done():
			t.Fatalf("轨迹 %d 状态为 %s，期望 %s", id, status, expected)
		case <-ticker.C:
		}
	}
}
