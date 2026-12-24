package queue

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/vcs"
)

// ErrShuttingDown is returned by Enqueue once Shutdown has started, and is the
// cancellation cause of checks still running when the shutdown deadline hits.
var ErrShuttingDown = pkg.ErrShuttingDown

// DefaultCancelGrace is how long Shutdown waits, after cancelling the checks
// still running at its deadline, for them to unwind and report their final
// status (which takes up to 4s on its own).
const DefaultCancelGrace = 8 * time.Second

// droppedNotifyTimeout bounds posting the "request dropped" comments.
const droppedNotifyTimeout = 5 * time.Second

// AIReviewChecker is the interface for the AI review checker (mirrors events.AIReviewChecker).
type AIReviewChecker interface {
	Check(ctx context.Context, request checks.Request) (vcs.AIReviewResult, error)
	AggregateReviews(ctx context.Context, appReviews map[string]string) (string, error)
}

// ProcessFunc is the function signature for processing a check request
type ProcessFunc func(ctx context.Context, pr vcs.PullRequest, ctr container.Container, processors []checks.ProcessorEntry, aiReviewChecker AIReviewChecker) error

// CheckRequest represents a PR check request to be queued
type CheckRequest struct {
	PullRequest     vcs.PullRequest
	Container       container.Container
	Processors      []checks.ProcessorEntry
	AIReviewChecker AIReviewChecker
	Timestamp       time.Time

	// queuedStatusDone is closed once the queued status call has returned,
	// so no later status can be overtaken by it.
	queuedStatusDone   chan struct{}
	queuedStatusCtx    context.Context
	cancelQueuedStatus context.CancelFunc

	pickedUp bool // set under RepoQueue.mu once the worker begins or skips it
}

// queuedStatusTimeout bounds the queued status call made at enqueue time.
const queuedStatusTimeout = 20 * time.Second

// skippedStatusTimeout bounds the status of a queued request the PR moved past.
const skippedStatusTimeout = 10 * time.Second

func newCheckRequest(params EnqueueParams) *CheckRequest {
	ctx, cancel := context.WithTimeout(context.Background(), queuedStatusTimeout)
	return &CheckRequest{
		PullRequest:     params.PullRequest,
		Container:       params.Container,
		Processors:      params.Processors,
		AIReviewChecker: params.AIReviewChecker,
		Timestamp:       time.Now(),

		queuedStatusDone:   make(chan struct{}),
		queuedStatusCtx:    ctx,
		cancelQueuedStatus: cancel,
	}
}

// postQueuedStatus marks the commit as queued, so a merge that waits for the
// status isn't let through while the check waits its turn. It runs once the
// request is in the queue and closes queuedStatusDone when it returns.
func postQueuedStatus(request *CheckRequest) {
	defer close(request.queuedStatusDone)
	defer request.cancelQueuedStatus()
	if request.Container.VcsClient == nil {
		return
	}
	if err := request.Container.VcsClient.CommitStatus(request.queuedStatusCtx, request.PullRequest, pkg.StateQueued); err != nil {
		log.Warn().Err(err).
			Str("repo", request.PullRequest.CloneURL).
			Int("check_id", request.PullRequest.CheckID).
			Msg("failed to set queued commit status")
	}
}

// RepoQueue manages a queue of check requests for a single repository
type RepoQueue struct {
	repoURL      string
	queue        chan *CheckRequest
	done         chan struct{}
	wg           sync.WaitGroup
	mu           sync.Mutex
	queuedAt     time.Time
	processed    int
	checkTimeout time.Duration
	processFunc  ProcessFunc
	rootCtx      context.Context

	latest  map[int]latestCommit
	running map[int]runningCheck
	runs    uint64 // numbers the entries of running
}

// latestCommit is the commit to check for a PR, and what asked for it.
type latestCommit struct {
	sha     string
	trigger vcs.Trigger
}

type runningCheck struct {
	sha    string
	run    uint64 // tells one run from the next, even of the same commit
	cancel context.CancelCauseFunc
}

// QueueManager manages all repository queues
type QueueManager struct {
	queues       map[string]*RepoQueue
	mu           sync.RWMutex
	queueSize    int
	checkTimeout time.Duration
	processFunc  ProcessFunc
	rootCtx      context.Context
	cancelAll    context.CancelCauseFunc
	cancelGrace  time.Duration
	// closing is set by Shutdown under mu; Enqueue checks it under mu, so no
	// request is accepted after the queues have been told to stop.
	closing bool
}

// Config holds queue manager configuration
type Config struct {
	QueueSize    int
	CheckTimeout time.Duration
	// CancelGrace is how long Shutdown waits for in-flight checks to wind down after cancelling them.
	CancelGrace time.Duration
}

// NewQueueManager creates a new queue manager
func NewQueueManager(cfg Config, processFunc ProcessFunc) *QueueManager {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 100 // Default buffer size
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = DefaultCancelGrace
	}

	rootCtx, cancelAll := context.WithCancelCause(context.Background())
	return &QueueManager{
		rootCtx:      rootCtx,
		cancelAll:    cancelAll,
		cancelGrace:  cfg.CancelGrace,
		queues:       make(map[string]*RepoQueue),
		queueSize:    cfg.QueueSize,
		checkTimeout: cfg.CheckTimeout,
		processFunc:  processFunc,
	}
}

// EnqueueParams contains the parameters for enqueueing a check request
type EnqueueParams struct {
	PullRequest     vcs.PullRequest
	Container       container.Container
	Processors      []checks.ProcessorEntry
	AIReviewChecker AIReviewChecker
}

// Enqueue adds a check request to the appropriate repository queue
// Returns error if queue is full (non-blocking)
func (qm *QueueManager) Enqueue(ctx context.Context, params EnqueueParams) error {
	// extract the url from pullrequest, use it as the key
	repoURL, err := pkg.Canonicalize(params.PullRequest.CloneURL)
	if err != nil {
		return fmt.Errorf("failed to canonicalize repo URL: %w", err)
	}
	repoKey := fmt.Sprintf("%s/%s", repoURL.Host, repoURL.Path)

	// Get or create queue for this repo using double-checked locking for better concurrency
	// Fast path: read lock to check if queue exists
	qm.mu.RLock()
	queue, exists := qm.queues[repoKey]
	qm.mu.RUnlock()

	if !exists {
		// Slow path: write lock to create queue
		qm.mu.Lock()
		if qm.closing {
			qm.mu.Unlock()
			return ErrShuttingDown
		}
		// Double-check in case another goroutine created it while we were waiting for the lock
		queue, exists = qm.queues[repoKey]
		if !exists {
			queue = &RepoQueue{
				repoURL:      params.PullRequest.CloneURL,
				queue:        make(chan *CheckRequest, qm.queueSize),
				done:         make(chan struct{}),
				queuedAt:     time.Now(),
				checkTimeout: qm.checkTimeout,
				processFunc:  qm.processFunc,
				rootCtx:      qm.rootCtx,
				latest:       make(map[int]latestCommit),
				running:      make(map[int]runningCheck),
			}
			qm.queues[repoKey] = queue

			// Start dedicated worker goroutine for this repo
			queue.wg.Add(1)
			go queue.startWorker()

			log.Info().
				Str("repo", params.PullRequest.CloneURL).
				Int("queue_size", qm.queueSize).
				Msg("created new queue and started worker")
		}
		qm.mu.Unlock()
	}

	request := newCheckRequest(params)

	// Hold the read lock while sending, so Shutdown (which takes the write
	// lock to set closing) can't close the queue between the check and the
	// send. The send doesn't block. offer supersedes only once the request
	// is queued: during shutdown, or with the queue full, it would cancel a
	// running check for a commit that will then not be checked either.
	qm.mu.RLock()
	sent, duplicate, closing := false, false, qm.closing
	if !closing {
		sent, duplicate = queue.offer(request)
	}
	qm.mu.RUnlock()

	if sent {
		// Asynchronous, so the webhook returns quickly.
		go postQueuedStatus(request)
	} else {
		request.cancelQueuedStatus()
	}

	switch {
	case closing:
		return ErrShuttingDown
	case duplicate:
		log.Info().
			Str("repo", params.PullRequest.CloneURL).
			Int("check_id", params.PullRequest.CheckID).
			Str("sha", params.PullRequest.SHA).
			Msg("label filter added to a commit already being checked, not checking it twice")
		return nil
	case sent:
		repoWorkerRequestsTotal.Inc()
		repoWorkerQueueSize.WithLabelValues(repoKey).Set(float64(len(queue.queue)))
		qm.updateTotalQueueMetrics()
		log.Info().
			Str("repo", params.PullRequest.CloneURL).
			Int("check_id", params.PullRequest.CheckID).
			Int("queue_length", len(queue.queue)).
			Msg("enqueued PR check request")
		return nil
	default:
		// Queue is full, return error immediately without blocking
		log.Warn().
			Str("repo", params.PullRequest.CloneURL).
			Int("check_id", params.PullRequest.CheckID).
			Int("queue_size", qm.queueSize).
			Msg("queue full, rejecting request")
		return fmt.Errorf("queue full for repo %s (queue size: %d)", params.PullRequest.CloneURL, qm.queueSize)
	}
}

// startWorker processes check requests sequentially for this repository. It
// takes no context on purpose: it outlives the webhook that started it, and
// its checks run under the queue manager's root context.
//
//nolint:contextcheck // see above
func (rq *RepoQueue) startWorker() {
	defer rq.wg.Done()

	log.Info().
		Str("repo", rq.repoURL).
		Msg("worker started, waiting for requests")

	for {
		// Check done first: when both channels are ready, select picks at
		// random, and a worker must not start a new check after Shutdown.
		select {
		case <-rq.done:
			rq.stop()
			return
		default:
		}

		select {
		case request := <-rq.queue:
			select {
			case <-rq.done:
				rq.notifyDropped(context.Background(), []*CheckRequest{request})
				rq.stop()
				return
			default:
			}
			rq.processRequest(request)
		case <-rq.done:
			rq.stop()
			return
		}
	}
}

func (rq *RepoQueue) stop() {
	log.Info().
		Str("repo", rq.repoURL).
		Int("processed", rq.processed).
		Msg("worker shutting down")
}

// drain removes and returns every request still waiting in the queue.
func (rq *RepoQueue) drain() []*CheckRequest {
	var requests []*CheckRequest
	for {
		select {
		case request := <-rq.queue:
			requests = append(requests, request)
		default:
			return requests
		}
	}
}

// notifyDropped gives each commit whose queued requests the shutdown dropped
// an error status, and comments once on each of their PRs so the author knows
// to re-trigger the check.
func (rq *RepoQueue) notifyDropped(ctx context.Context, requests []*CheckRequest) {
	if len(requests) == 0 {
		return
	}

	// Deduplicate by PR to avoid rate limiting (multiple items for same PR = 1 comment)
	prMap := make(map[int]*CheckRequest, len(requests)) // key: CheckID
	for _, request := range requests {
		prMap[request.PullRequest.CheckID] = request
	}

	log.Warn().
		Str("repo", rq.repoURL).
		Int("dropped_count", len(requests)).
		Int("unique_prs", len(prMap)).
		Msg("shutdown initiated, notifying PRs about dropped requests")

	// Every dropped commit was reported as queued; it gets an error status so
	// none stays queued. Each commit's error status waits for its queued
	// status calls to return, uncancelled, so a queued write the VCS already
	// received can't land last. The statuses and the comments get their own
	// budgets and run side by side, so a slow status call delays nothing else.
	bySHA := make(map[string][]*CheckRequest, len(requests))
	for _, request := range requests {
		bySHA[request.PullRequest.SHA] = append(bySHA[request.PullRequest.SHA], request)
	}
	var wg sync.WaitGroup
	for _, sameSHA := range bySHA {
		wg.Go(func() {
			for _, request := range sameSHA {
				<-request.queuedStatusDone
			}
			request := sameSHA[0]
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), droppedNotifyTimeout)
			defer cancel()
			if err := request.Container.VcsClient.CommitStatus(ctx, request.PullRequest, pkg.StateError); err != nil {
				log.Error().Err(err).Caller().
					Str("repo", request.PullRequest.CloneURL).
					Int("check_id", request.PullRequest.CheckID).
					Msg("failed to set the status of a dropped request")
			}
		})
	}
	wg.Go(func() { rq.postDroppedComments(ctx, prMap) })
	wg.Wait()
}

// postDroppedComments asks each PR with a dropped request to re-trigger it.
func (rq *RepoQueue) postDroppedComments(ctx context.Context, prMap map[int]*CheckRequest) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), droppedNotifyTimeout)
	defer cancel()

	for _, request := range prMap {
		if ctx.Err() != nil {
			log.Warn().Msg("timeout reached while notifying PRs, stopping")
			return
		}
		message := fmt.Sprintf("⚠️ Kubechecks is shutting down. This check request was dropped.\n\n"+
			"Please re-trigger by commenting `%s`.",
			request.Container.Config.ReplanCommentMessage)

		if _, err := request.Container.VcsClient.PostMessage(ctx, request.PullRequest, vcs.WithReportMarker(request.Container.Config.Identifier, message)); err != nil {
			log.Error().
				Err(err).
				Caller().
				Str("repo", request.PullRequest.CloneURL).
				Int("check_id", request.PullRequest.CheckID).
				Msg("failed to post shutdown notification")
		} else {
			log.Debug().
				Caller().
				Str("repo", request.PullRequest.CloneURL).
				Int("check_id", request.PullRequest.CheckID).
				Msg("posted shutdown notification")
		}
	}
}

// setSkipped gives a queued request the PR moved past a final status, so its
// commit doesn't stay queued.
func setSkipped(ctx context.Context, request *CheckRequest) {
	if request.Container.VcsClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), skippedStatusTimeout)
	defer cancel()
	if err := request.Container.VcsClient.CommitStatus(ctx, request.PullRequest, pkg.StateSkip); err != nil {
		log.Warn().Err(err).
			Str("repo", request.PullRequest.CloneURL).
			Int("check_id", request.PullRequest.CheckID).
			Msg("failed to set skipped commit status")
	}
}

// processRequest handles a single check request
func (rq *RepoQueue) processRequest(request *CheckRequest) {
	start := time.Now()
	timer := prometheus.NewTimer(repoWorkerProcessingDuration)
	defer timer.ObserveDuration()

	log.Info().
		Str("repo", request.PullRequest.CloneURL).
		Int("check_id", request.PullRequest.CheckID).
		Dur("queued_for", time.Since(request.Timestamp)).
		Msg("worker processing request")

	// Bounded by queuedStatusTimeout. The check sets Running when it starts,
	// so the queued status must have landed by then.
	<-request.queuedStatusDone
	// Shutdown may have begun during that wait: this request was in neither
	// the queue nor the drained list, so it is dropped here, not started.
	select {
	case <-rq.done:
		rq.notifyDropped(rq.rootCtx, []*CheckRequest{request})
		return
	default:
	}

	ctx, ok := rq.begin(request, rq.headIfBehind(request))
	if !ok {
		log.Info().
			Str("repo", request.PullRequest.CloneURL).
			Int("check_id", request.PullRequest.CheckID).
			Str("sha", request.PullRequest.SHA).
			Msg("skipping check for a commit the PR has moved past")
		setSkipped(rq.rootCtx, request)
		return
	}
	defer rq.end(request.PullRequest)
	if rq.checkTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, rq.checkTimeout)
		defer cancel()
	}

	err := rq.processFunc(
		ctx,
		request.PullRequest,
		request.Container,
		request.Processors,
		request.AIReviewChecker,
	)
	if err != nil {
		repoWorkerRequestsFailed.Inc()
		log.Error().
			Str("repo", request.PullRequest.CloneURL).
			Int("check_id", request.PullRequest.CheckID).
			Err(err).
			Msg("worker failed to process request, continuing to next request")
		return
	}

	// Update metrics
	rq.mu.Lock()
	rq.processed++
	processed := rq.processed
	rq.mu.Unlock()

	log.Info().
		Str("repo", request.PullRequest.CloneURL).
		Int("check_id", request.PullRequest.CheckID).
		Dur("duration", time.Since(start)).
		Int("total_processed", processed).
		Msg("worker completed request")
}

// offer queues request, recording its commit as the one to check for the PR
// and, once a head read names its commit, cancelling the running check for
// another commit (see supersedeIfHead). It does neither when
// the queue is full.
//
// It reports a duplicate, changing nothing, when request is for the same
// commit as one already queued or running and the two are an opened and a
// labeled event (or two labeled ones): a PR opened with the filter label on
// gets both events, in either order.
//
// The send doesn't block, so it happens under rq.mu: a worker can't begin the
// request before its commit is recorded, and a duplicate can't be judged
// against a request that then fails to queue.
func (rq *RepoQueue) offer(request *CheckRequest) (sent, duplicate bool) {
	pr := request.PullRequest
	rq.mu.Lock()
	defer rq.mu.Unlock()
	// The catch-up adds nothing for a commit already queued or running, as
	// when its webhook got here first.
	if prev, ok := rq.latest[pr.CheckID]; ok && prev.sha == pr.SHA && (sameOpening(prev.trigger, pr.Trigger) || pr.Trigger == vcs.TriggerCatchUp) {
		return false, true
	}
	select {
	case rq.queue <- request:
	default:
		return false, false
	}
	rq.latest[pr.CheckID] = latestCommit{sha: pr.SHA, trigger: pr.Trigger}
	if r, ok := rq.running[pr.CheckID]; ok && r.sha != pr.SHA {
		go rq.supersedeIfHead(request, r.run)
	}
	return true, false
}

// sameOpening reports whether two triggers for the same commit are the
// opened and labeled events of one PR being opened with its label.
func sameOpening(a, b vcs.Trigger) bool {
	isOpening := func(t vcs.Trigger) bool { return t == vcs.TriggerOpened || t == vcs.TriggerLabel }
	return (a == vcs.TriggerLabel || b == vcs.TriggerLabel) && isOpening(a) && isOpening(b)
}

// Events can arrive late or be redelivered, so the last one to arrive isn't
// always for the newest commit. The queue never drops an event on arrival,
// and reads the PR head (outside the webhook handler) before it stops a
// check or skips one:
//
//   - A running check for another commit is cancelled only once a head read
//     names the new event's commit (supersedeIfHead).
//   - A queued request is skipped only when a head read names the commit
//     the PR has queued after it (begin).
//
// When the head can't be read, or a read is out of date, nothing is stopped
// or skipped: a check runs that didn't need to, and isn't posted if its
// commit isn't the head when it finishes, but every push is checked.

// headLookupTimeout bounds one read of the PR head.
const headLookupTimeout = 5 * time.Second

// supersedeReads and supersedeReadInterval are how often supersedeIfHead reads
// the PR head, in case the first read predates the push.
const (
	supersedeReads        = 3
	supersedeReadInterval = time.Second
)

// lookupHead returns the PR's head commit, or "" when it can't be read.
func lookupHead(ctx context.Context, request *CheckRequest) string {
	client := request.Container.VcsClient
	if client == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, headLookupTimeout)
	defer cancel()
	head, err := client.GetPullRequestHeadSHA(ctx, request.PullRequest)
	if err != nil {
		log.Warn().Err(err).
			Str("repo", request.PullRequest.CloneURL).
			Int("check_id", request.PullRequest.CheckID).
			Msg("could not read the PR head")
		return ""
	}
	return head
}

// supersedeIfHead cancels run, the PR's check running when request was
// queued, once a head read names request's commit. It cancels nothing once
// that run has ended, once the worker has picked request up (begun or
// skipped it), or once the queue is shutting down (request was then dropped,
// and run should finish). Otherwise request waits its turn.
func (rq *RepoQueue) supersedeIfHead(request *CheckRequest, run uint64) {
	pr := request.PullRequest
	for i := range supersedeReads {
		if i > 0 {
			select {
			case <-time.After(supersedeReadInterval):
			case <-rq.rootCtx.Done():
				return
			}
		}
		if lookupHead(rq.rootCtx, request) != pr.SHA {
			continue
		}
		rq.mu.Lock()
		defer rq.mu.Unlock()
		select {
		case <-rq.done:
			return
		default:
		}
		if r, ok := rq.running[pr.CheckID]; ok && r.run == run && !request.pickedUp {
			r.cancel(pkg.ErrCheckSuperseded)
		}
		return
	}
}

// headIfBehind returns the PR head when the PR has a newer request queued
// than request, or "".
func (rq *RepoQueue) headIfBehind(request *CheckRequest) string {
	rq.mu.Lock()
	latest, ok := rq.latest[request.PullRequest.CheckID]
	rq.mu.Unlock()
	if !ok || latest.sha == request.PullRequest.SHA {
		return ""
	}
	return lookupHead(rq.rootCtx, request)
}

// begin records request's check as running, unless head, the PR's head as
// read by headIfBehind, is the commit the PR has queued after it.
func (rq *RepoQueue) begin(request *CheckRequest, head string) (context.Context, bool) {
	rq.mu.Lock()
	defer rq.mu.Unlock()
	request.pickedUp = true
	pr := request.PullRequest
	if latest, ok := rq.latest[pr.CheckID]; ok && latest.sha != pr.SHA && latest.sha == head {
		return nil, false
	}
	ctx, cancel := context.WithCancelCause(rq.rootCtx)
	rq.runs++
	rq.running[pr.CheckID] = runningCheck{sha: pr.SHA, run: rq.runs, cancel: cancel}
	return ctx, true
}

func (rq *RepoQueue) end(pr vcs.PullRequest) {
	rq.mu.Lock()
	defer rq.mu.Unlock()
	if r, ok := rq.running[pr.CheckID]; ok && r.sha == pr.SHA {
		r.cancel(nil)
		delete(rq.running, pr.CheckID)
	}
	if rq.latest[pr.CheckID].sha == pr.SHA {
		delete(rq.latest, pr.CheckID)
	}
}

// Shutdown stops accepting requests, tells the PRs whose requests were still
// queued to re-trigger them, and waits for the running checks to finish. If
// ctx ends first, it cancels the running checks with ErrShuttingDown and gives
// them cancelGrace to report their final status.
func (qm *QueueManager) Shutdown(ctx context.Context) error {
	log.Info().Msg("shutting down queue manager")

	qm.mu.Lock()
	qm.closing = true
	queues := make([]*RepoQueue, 0, len(qm.queues))
	for _, queue := range qm.queues {
		queues = append(queues, queue)
	}
	qm.mu.Unlock()

	var wg sync.WaitGroup
	for _, queue := range queues {
		// Signal the worker to stop after its current check, and notify the
		// requests that will not run now rather than after that check.
		close(queue.done)
		wg.Go(func() { queue.notifyDropped(ctx, queue.drain()) })
		wg.Go(queue.wg.Wait)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Info().Msg("all queue workers shutdown successfully")
		return nil
	case <-ctx.Done():
		log.Warn().Msg("queue shutdown timed out, cancelling in-flight checks")
		qm.cancelAll(ErrShuttingDown)
		select {
		case <-done:
		case <-time.After(qm.cancelGrace):
			log.Warn().Dur("grace", qm.cancelGrace).Msg("cancelled checks did not finish in time")
		}
		return ctx.Err()
	}
}

// GetStats returns statistics about all queues
func (qm *QueueManager) GetStats() map[string]any {
	qm.mu.RLock()
	defer qm.mu.RUnlock()

	stats := make(map[string]any)
	stats["total_queues"] = len(qm.queues)

	queues := make([]map[string]any, 0, len(qm.queues))
	for _, queue := range qm.queues {
		queue.mu.Lock()
		queueStats := map[string]any{
			"repo_url":     queue.repoURL,
			"queue_length": len(queue.queue),
			"queue_cap":    cap(queue.queue),
			"processed":    queue.processed,
			"queued_since": time.Since(queue.queuedAt).String(),
		}
		queue.mu.Unlock()
		queues = append(queues, queueStats)
	}
	stats["queues"] = queues

	return stats
}

// updateTotalQueueMetrics updates aggregate queue metrics
func (qm *QueueManager) updateTotalQueueMetrics() {
	qm.mu.Lock()
	defer qm.mu.Unlock()

	var totalSize int
	for _, queue := range qm.queues {
		totalSize += len(queue.queue)
	}

	repoWorkerQueueTotal.Set(float64(totalSize))
	repoWorkerQueueCount.Set(float64(len(qm.queues)))
}
