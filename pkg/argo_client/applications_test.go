package argo_client

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type closeCounter struct{ closed int }

func (c *closeCounter) Close() error { c.closed++; return nil }

func TestCallArgo(t *testing.T) {
	closer := &closeCounter{}
	open := func(context.Context) (io.Closer, string, error) { return closer, "client", nil }

	got, err := callArgo(t.Context(), "span", open, "span error", "failed to get",
		func(_ context.Context, c string) (string, error) { return c + " answered", nil })
	require.NoError(t, err)
	assert.Equal(t, "client answered", got)
	assert.Equal(t, 1, closer.closed, "the client is closed after the call")

	boom := errors.New("boom")
	_, err = callArgo(t.Context(), "span", open, "span error", "failed to get",
		func(context.Context, string) (string, error) { return "", boom })
	require.ErrorIs(t, err, boom)
	assert.Equal(t, "failed to get: boom", err.Error())
	assert.Equal(t, 2, closer.closed)

	_, err = callArgo(t.Context(), "span", func(context.Context) (io.Closer, string, error) { return nil, "", boom }, "span error", "failed to get",
		func(context.Context, string) (string, error) { t.Fatal("called without a client"); return "", nil })
	assert.Equal(t, boom, err, "an error opening the client is returned as is")
}
