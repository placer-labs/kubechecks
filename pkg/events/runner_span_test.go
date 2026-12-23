package events

import (
	"context"
	"errors"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/msg"
)

// Every check span has to end, with the error recorded, by the time Wait returns.
func TestRunnerEndsCheckSpans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	note := msg.NewMessage("repo", 1, 42, new(vcsmocks.MockClient))
	note.AddNewApp(context.Background(), "app")
	runner := newRunner(
		container.Container{}, v1alpha1.Application{}, "app", "1.30.0",
		nil, nil, zerolog.Nop(), note, nil, nil, nil,
	)

	runner.Run(context.Background(), "passing", func(context.Context, checks.Request) (msg.Result, error) {
		return msg.Result{State: pkg.StateSuccess}, nil
	}, pkg.StatePanic)
	runner.Run(context.Background(), "failing", func(context.Context, checks.Request) (msg.Result, error) {
		return msg.Result{}, errors.New("boom")
	}, pkg.StatePanic)
	runner.Run(context.Background(), "exploding", func(context.Context, checks.Request) (msg.Result, error) {
		panic("kaboom")
	}, pkg.StatePanic)
	runner.Wait()

	ended := map[string]codes.Code{}
	for _, span := range recorder.Ended() {
		ended[span.Name()] = span.Status().Code
	}
	require.Contains(t, ended, "passing")
	assert.Equal(t, codes.Unset, ended["passing"])
	assert.Equal(t, codes.Error, ended["failing"])
	assert.Equal(t, codes.Error, ended["exploding"])
}

// One worker per allowed concurrent check, and never none, or queued apps would
// wait forever.
func TestWorkerCount(t *testing.T) {
	for configured, want := range map[int]int{0: 1, 1: 1, 3: 3, 32: 32} {
		ce := &CheckEvent{ctr: container.Container{Config: config.ServerConfig{MaxConcurrentChecks: configured}}}
		assert.Equal(t, want, ce.workerCount(), "max-concurrent-checks=%d", configured)
	}
}
