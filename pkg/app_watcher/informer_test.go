package app_watcher

import (
	"testing"

	appv1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zapier/kubechecks/pkg/config"
)

// Only Applications and ApplicationSets in enabled namespaces are listed.
func TestKeepAllowedNamespaces(t *testing.T) {
	cfg := config.ServerConfig{ArgoCDNamespace: "argocd", AdditionalAppsNamespaces: []string{"team-a"}}
	in := func(ns string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: ns + "-app", Namespace: ns} }

	apps := &appv1alpha1.ApplicationList{Items: []appv1alpha1.Application{
		{ObjectMeta: in("argocd")}, {ObjectMeta: in("other")}, {ObjectMeta: in("team-a")},
	}}
	require.NoError(t, keepAllowedNamespaces(apps, cfg))
	var names []string
	for _, a := range apps.Items {
		names = append(names, a.Name)
	}
	assert.Equal(t, []string{"argocd-app", "team-a-app"}, names)

	appSets := &appv1alpha1.ApplicationSetList{Items: []appv1alpha1.ApplicationSet{
		{ObjectMeta: in("other")}, {ObjectMeta: in("argocd")},
	}}
	require.NoError(t, keepAllowedNamespaces(appSets, cfg))
	require.Len(t, appSets.Items, 1)
	assert.Equal(t, "argocd-app", appSets.Items[0].Name)
}

func TestWatchNamespace(t *testing.T) {
	assert.Equal(t, "argocd", watchNamespace(config.ServerConfig{ArgoCDNamespace: "argocd"}))
	assert.Empty(t, watchNamespace(config.ServerConfig{ArgoCDNamespace: "argocd", AdditionalAppsNamespaces: []string{"x"}}))
}
