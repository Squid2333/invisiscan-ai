package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostTrackWorkerRestart(t *testing.T) {
	ctx, dsn, pool := postTrackPostgres(t)
	s := store.New(pool)
	camera := recoveryCamera(t, ctx, pool, "post-track-restart")
	track := postTrackEnded(t, ctx, pool, camera)
	marker := filepath.Join(t.TempDir(), "claimed")
	process := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPostTrackWorkerProcess$")
		cmd.Env = append(os.Environ(),
			"INVISISCAN_POST_TRACK_TEST_MODE="+mode,
			"INVISISCAN_POST_TRACK_TEST_DSN="+dsn,
			fmt.Sprintf("INVISISCAN_POST_TRACK_TEST_CAMERA=%d", camera),
			fmt.Sprintf("INVISISCAN_POST_TRACK_TEST_TRACK=%d", track),
			"INVISISCAN_POST_TRACK_TEST_MARKER="+marker,
		)
		return cmd
	}

	first := process("kill")
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = first.Wait()
		close(done)
	}()
	defer func() {
		_ = first.Process.Kill()
		<-done
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err := os.Stat(marker)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-done:
			t.Fatalf("子进程在认领前退出：%v", exitErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}

	var deadline time.Time
	if err := pool.QueryRow(ctx, "SELECT locked_until FROM tracks WHERE id=$1 AND status='classified'", track).
		Scan(&deadline); err != nil {
		t.Fatalf("第一阶段已提交，第二阶段应已取得租约：%v", err)
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-done
	var killed *exec.ExitError
	if !errors.As(exitErr, &killed) || killed.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("子进程未被 SIGKILL 结束：%v", exitErr)
	}
	if _, err := s.ClaimPostTrack(ctx, camera, store.PostTrackStages{Indoor: true}, "competitor", time.Second); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("原进程退出后、租约到期前不应能重领：%v", err)
	}
	if output, err := process("resume").CombinedOutput(); err != nil {
		t.Fatalf("新 worker 未从已提交阶段续做：%v\n%s", err, output)
	}
	var updated time.Time
	if err := pool.QueryRow(ctx, "SELECT updated_at FROM tracks WHERE id=$1 AND status='identified' AND locked_by IS NULL",
		track).Scan(&updated); err != nil || updated.Before(deadline) {
		t.Fatalf("恢复时间=%s，旧租约到期=%s，%v", updated, deadline, err)
	}
	images, err := s.ListTrackImages(ctx, track)
	if err != nil || len(images) != 1 || images[0].ObjectKey != "tests/post-track/restart-seg.jpg" {
		t.Fatalf("恢复后应保留原已提交的产物登记：%v，%v", images, err)
	}
}

func TestPostTrackWorkerProcess(t *testing.T) {
	mode := os.Getenv("INVISISCAN_POST_TRACK_TEST_MODE")
	if mode == "" {
		t.Skip("由重启集成测试调用")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	camera, err := strconv.ParseInt(os.Getenv("INVISISCAN_POST_TRACK_TEST_CAMERA"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	track, err := strconv.ParseInt(os.Getenv("INVISISCAN_POST_TRACK_TEST_TRACK"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, os.Getenv("INVISISCAN_POST_TRACK_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	options := postTrackOptions{policy: testPostTrackPolicy(), handlers: make(map[string]postTrackHandler)}
	options.policy.leaseFor = 5 * time.Second
	if mode == "kill" {
		options.handlers["ended"] = func(_ context.Context, lease store.PostTrackLease) (store.PostTrackResult, error) {
			category := "indoor"
			return store.PostTrackResult{Status: "classified", Category: &category,
				Persist: func(ctx context.Context, tx *store.Store) error {
					return tx.InsertTrackImages(ctx, lease.TrackID, []store.TrackImage{
						{Kind: "seg", Seq: 0, ObjectKey: "tests/post-track/restart-seg.jpg"},
					})
				},
			}, nil
		}
		options.handlers["classified"] = func(ctx context.Context, _ store.PostTrackLease) (store.PostTrackResult, error) {
			if err := os.WriteFile(os.Getenv("INVISISCAN_POST_TRACK_TEST_MARKER"), nil, 0600); err != nil {
				return store.PostTrackResult{}, err
			}
			<-ctx.Done()
			return store.PostTrackResult{}, ctx.Err()
		}
		if err := newPostTrackWorker(store.New(pool), camera, mode, options).run(ctx); err != nil {
			t.Fatal(err)
		}
		t.Fatal("子进程应在持租约期间被中止")
	}

	options.handlers["ended"] = func(context.Context, store.PostTrackLease) (store.PostTrackResult, error) {
		t.Error("重启后不应重跑已提交的阶段")
		return store.PostTrackResult{}, errors.New("已完成阶段被重复执行")
	}
	options.handlers["classified"] = func(context.Context, store.PostTrackLease) (store.PostTrackResult, error) {
		return store.PostTrackResult{Status: "identified"}, nil
	}
	done := make(chan error, 1)
	go func() { done <- newPostTrackWorker(store.New(pool), camera, mode, options).run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	requireTrackStatus(t, ctx, pool, track, "identified")
}
