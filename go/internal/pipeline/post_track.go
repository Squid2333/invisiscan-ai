package pipeline

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/Squid2333/invisiscan-ai/go/internal/store"
)

// postTrackHandler 在数据库事务外处理一个阶段，返回需要一起提交的数据库结果。
type postTrackHandler func(context.Context, store.PostTrackLease) (store.PostTrackResult, error)

// postTrackPolicy 由启用处理器的一方提供，时长按实际处理步骤确定。
type postTrackPolicy struct {
	leaseFor, scanEvery, retryBase, retryMax time.Duration
	maxAttempts                              int32
}

// retryDelay 根据本阶段已经失败的次数计算下次间隔，翻倍前防止时长溢出。
func (p postTrackPolicy) retryDelay(previousFailures int32) time.Duration {
	delay := min(p.retryBase, p.retryMax)
	for ; previousFailures > 0 && delay < p.retryMax; previousFailures-- {
		if delay > p.retryMax/2 {
			return p.retryMax
		}
		delay *= 2
	}
	return delay
}

// postTrackOptions 将本轮启用的阶段和策略交给实时入口。
type postTrackOptions struct {
	handlers    map[string]postTrackHandler
	classifier  *trackClassification
	recognition *faceRecognition
	reidEnabled bool
	policy      postTrackPolicy
}

// postTrackWorker 仅从数据库取任务，channel 里只有可以合并的唤醒信号。
type postTrackWorker struct {
	queue    *store.Store
	cameraID int64
	workerID string
	options  postTrackOptions
	wake     chan struct{}
}

// newPostTrackWorker 为已归属的相机构建一个 worker，实际处理器随各阶段接入。
func newPostTrackWorker(queue *store.Store, cameraID int64, workerID string, options postTrackOptions) *postTrackWorker {
	if options.classifier != nil || options.recognition != nil {
		options.handlers = maps.Clone(options.handlers)
		if options.handlers == nil {
			options.handlers = make(map[string]postTrackHandler)
		}
		if options.classifier != nil {
			options.handlers["ended"] = options.classifier.handler(queue)
		}
		if options.recognition != nil {
			options.handlers["classified"] = options.recognition.handler(queue)
		}
	}
	return &postTrackWorker{
		queue: queue, cameraID: cameraID, workerID: workerID, options: options, wake: make(chan struct{}, 1),
	}
}

// notify 在轨迹提交后唤醒 worker。同一时间最多保留一条待处理通知。
func (w *postTrackWorker) notify() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// stages 将已注册的处理器转换成数据库的候选过滤条件。
func (w *postTrackWorker) stages() store.PostTrackStages {
	return store.PostTrackStages{
		Ended:  w.options.handlers["ended"] != nil,
		Indoor: w.options.handlers["classified"] != nil,
		ReID:   w.options.reidEnabled && w.options.handlers["pending_reid"] != nil,
	}
}

// run 启动时先查已提交的任务，以后由唤醒或定时扫描触发认领。
func (w *postTrackWorker) run(ctx context.Context) error {
	stages := w.stages()
	if stages == (store.PostTrackStages{}) {
		return nil
	}
	policy := w.options.policy
	if policy.leaseFor < time.Microsecond || policy.scanEvery <= 0 || policy.retryBase < time.Microsecond ||
		policy.retryMax < policy.retryBase || policy.maxAttempts <= 0 {
		return errors.New("轨迹后处理策略的时长或重试次数无效")
	}
	ticker := time.NewTicker(policy.scanEvery)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := w.drain(ctx, stages); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-ticker.C:
		}
	}
	return nil
}

// drain 一次最多持有一条轨迹的租约，提交结果后继续找下一条到期任务。
func (w *postTrackWorker) drain(ctx context.Context, stages store.PostTrackStages) error {
	policy := w.options.policy
	for ctx.Err() == nil {
		// 用认领前的本机时间估算处理期限，租约是否有效最终由数据库判断。
		deadline := time.Now().Add(policy.leaseFor)
		lease, err := w.queue.ClaimPostTrack(ctx, w.cameraID, stages, w.workerID, policy.leaseFor)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := w.handleClaim(ctx, lease, deadline); err != nil && !errors.Is(err, store.ErrPostTrackLeaseLost) {
			return err
		}
	}
	return nil
}

// handleClaim 控制单次处理期限，并在提交、失败和取消时统一清理暂存产物。
func (w *postTrackWorker) handleClaim(ctx context.Context, lease store.PostTrackLease, deadline time.Time) error {
	taskCtx, cancel := context.WithDeadline(ctx, deadline)
	result, failure := w.options.handlers[lease.Status](taskCtx, lease)
	cancel()
	if result.Cleanup != nil {
		defer result.Cleanup()
	}
	if ctx.Err() != nil {
		return nil
	}
	if failure == nil {
		err := w.queue.CompletePostTrack(ctx, lease, result)
		// 阶段产物写入失败已回滚，仍由当前租约记录失败并退避。
		var resultErr *store.PostTrackResultError
		if !errors.As(err, &resultErr) {
			return err
		}
		failure = resultErr
	}
	policy := w.options.policy
	return w.queue.FailPostTrack(ctx, lease, failure, policy.retryDelay(lease.Attempts), policy.maxAttempts)
}
