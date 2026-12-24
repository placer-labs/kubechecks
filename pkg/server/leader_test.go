package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/vcs"
)

type replica struct {
	srv       *Server
	catchUps  atomic.Int32
	checkDone chan error
}

// newReplica is a server whose catch-up finds one unchecked pull request and
// whose checks block until release closes, reporting how they ended.
func newReplica(t *testing.T, clientset *fake.Clientset, identity string, release <-chan struct{}) *replica {
	t.Helper()
	r := &replica{checkDone: make(chan error, 1)}
	client := vcsmocks.NewMockClient(t)
	client.On("ListOpenPullRequests", mock.Anything, "owner/repo").
		Run(func(mock.Arguments) { r.catchUps.Add(1) }).
		Return([]vcs.PullRequest{{CloneURL: "https://github.com/owner/repo.git", CheckID: 1, SHA: "abc"}}, nil).Maybe()
	client.On("HasCommitStatus", mock.Anything, mock.Anything).Return(false, nil).Maybe()
	client.On("CommitStatus", mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe() // "queued"

	cfg := config.ServerConfig{CatchupRepos: []string{"owner/repo"}, CheckTimeout: time.Hour}
	r.srv = NewServer(container.Container{VcsClient: client, Config: cfg}, nil, nil)
	r.srv.queueManager = queue.NewQueueManager(queue.Config{QueueSize: 10}, func(ctx context.Context, _ vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ queue.AIReviewChecker) error {
		select {
		case <-release:
			r.checkDone <- nil
		case <-ctx.Done():
			r.checkDone <- ctx.Err()
		}
		return nil
	})
	t.Cleanup(func() { _ = r.srv.queueManager.Shutdown(context.Background()) })

	lock, err := resourcelock.New(resourcelock.LeasesResourceLock, "kubechecks", "kubechecks",
		clientset.CoreV1(), clientset.CoordinationV1(), resourcelock.ResourceLockConfig{Identity: identity})
	require.NoError(t, err)
	r.srv.UseLeaderElection(lock)
	r.srv.leaseTimings.lease, r.srv.leaseTimings.renew, r.srv.leaseTimings.retry = time.Second, 600*time.Millisecond, 100*time.Millisecond
	return r
}

func (r *replica) stop() {
	r.srv.mu.Lock()
	stop := r.srv.stopElection
	r.srv.mu.Unlock()
	stop()
}

// Only the leader runs the catch-up. When it leaves, the other replica takes
// over and runs it, while the check the old leader queued keeps running.
func TestLeaderRunsStartupTasks(t *testing.T) {
	clientset := fake.NewClientset()
	release := make(chan struct{})
	a, b := newReplica(t, clientset, "a", release), newReplica(t, clientset, "b", release)
	a.srv.runStartupTasks(context.Background())
	require.Eventually(t, func() bool { return a.catchUps.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	b.srv.runStartupTasks(context.Background())
	t.Cleanup(b.stop)

	time.Sleep(1500 * time.Millisecond) // longer than a lease
	assert.Equal(t, int32(0), b.catchUps.Load(), "a follower ran the catch-up")

	a.stop() // releases the lease
	require.Eventually(t, func() bool { return b.catchUps.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(1), a.catchUps.Load())

	select {
	case err := <-a.checkDone:
		t.Fatalf("the old leader's check ended when it lost the lease: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-a.checkDone)
}

// Without leader election the startup tasks run on every replica, at once,
// as before.
func TestStartupTasksWithoutLeaderElection(t *testing.T) {
	release := make(chan struct{})
	r := newReplica(t, fake.NewClientset(), "a", release)
	r.srv.leaderLock = nil
	r.srv.runStartupTasks(context.Background())
	require.Eventually(t, func() bool { return r.catchUps.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Nil(t, r.srv.stopElection)
	close(release)
	require.NoError(t, <-r.checkDone)
}

// A replica told to shut down before Start reached the election never joins
// it, so it can't take the lease on its way out.
func TestNoElectionAfterShutdown(t *testing.T) {
	clientset := fake.NewClientset()
	release := make(chan struct{})
	r := newReplica(t, clientset, "a", release)
	t.Cleanup(func() {
		close(release) // a check the catch-up should not have queued
		if r.srv.stopElection != nil {
			r.stop()
		}
	})
	r.srv.BeginShutdown()
	r.srv.runStartupTasks(context.Background())

	time.Sleep(500 * time.Millisecond) // several retry periods
	assert.Zero(t, r.catchUps.Load())
	leases, err := clientset.CoordinationV1().Leases("kubechecks").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, leases.Items, "no lease taken")
}

// Without access to the Lease the replica keeps working: Start returns, the
// catch-up waits for the lease, and nothing crashes.
func TestLeaseForbidden(t *testing.T) {
	clientset := fake.NewClientset()
	clientset.PrependReactor("*", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, "kubechecks", errors.New("no RBAC"))
	})
	release := make(chan struct{})
	r := newReplica(t, clientset, "a", release)
	t.Cleanup(func() { close(release); r.stop() })
	r.srv.runStartupTasks(context.Background())

	time.Sleep(500 * time.Millisecond) // several retry periods
	assert.Zero(t, r.catchUps.Load())
}

// When leader election can't be set up, the replica runs no startup tasks.
func TestSkipStartupTasks(t *testing.T) {
	client := vcsmocks.NewMockClient(t) // strict: no catch-up calls
	srv := NewServer(container.Container{VcsClient: client, Config: config.ServerConfig{CatchupRepos: []string{"owner/repo"}}}, nil, nil)
	srv.SkipStartupTasks()
	srv.runStartupTasks(context.Background())
	time.Sleep(100 * time.Millisecond)
}
