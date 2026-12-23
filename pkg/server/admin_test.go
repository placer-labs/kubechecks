package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
)

func get(h http.Handler, path string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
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
	assert.Equal(t, http.StatusOK, get(h, "/debug/pprof/cmdline"))
}
