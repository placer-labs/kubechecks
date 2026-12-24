package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
)

func get(h http.Handler, path string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil))
	return rec.Code
}

func TestAdminHandlerServesProbesAndMetrics(t *testing.T) {
	s := &Server{}
	h := s.adminHandler()

	assert.Equal(t, http.StatusOK, get(h, "/live"))
	assert.Equal(t, http.StatusOK, get(h, "/ready"))
	assert.Equal(t, http.StatusOK, get(h, "/metrics"))
	assert.Equal(t, http.StatusNotFound, get(h, "/debug/pprof/"), "pprof is off unless enabled")
	assert.Equal(t, http.StatusNotFound, get(h, "/hooks/github/project"), "webhooks are not served on the admin port")

	s.BeginShutdown()
	assert.Equal(t, http.StatusServiceUnavailable, get(h, "/ready"))
	assert.Equal(t, http.StatusOK, get(h, "/live"))
}

func TestAdminHandlerServesPprofWhenEnabled(t *testing.T) {
	s := &Server{ctr: container.Container{Config: config.ServerConfig{EnablePprof: true}}}
	h := s.adminHandler()

	assert.Equal(t, http.StatusOK, get(h, "/debug/pprof/"))
	assert.Equal(t, http.StatusOK, get(h, "/debug/pprof/goroutine?debug=1"))
	assert.Equal(t, http.StatusOK, get(h, "/debug/pprof/symbol"))
	assert.Equal(t, http.StatusNotFound, get(h, "/debug/pprof/cmdline"), "the process arguments are not served")
}

func TestListenAdmin(t *testing.T) {
	for _, addr := range []string{"", AdminAddrOff} {
		s := &Server{ctr: container.Container{Config: config.ServerConfig{AdminAddr: addr}}}
		srv, l, err := s.listenAdmin(t.Context())
		require.NoError(t, err)
		assert.Nil(t, srv, "admin-addr %q disables the listener", addr)
		assert.Nil(t, l)
	}

	taken, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = taken.Close() })
	s := &Server{ctr: container.Container{Config: config.ServerConfig{AdminAddr: taken.Addr().String()}}}
	_, _, err = s.listenAdmin(t.Context())
	assert.ErrorContains(t, err, "failed to start admin server", "a taken port must fail startup")
}
