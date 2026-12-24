package app_watcher

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	appv1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned"
	applisters "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/glob"
	"github.com/rs/zerolog/log"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"

	"github.com/zapier/kubechecks/pkg/appdir"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
)

// ApplicationWatcher is the controller that watches ArgoCD Application resources via the Kubernetes API
type ApplicationWatcher struct {
	applicationClientset appclientset.Interface
	appInformer          cache.SharedIndexInformer
	appLister            applisters.ApplicationLister

	vcsToArgoMap appdir.VcsToArgoMap
}

// NewApplicationWatcher creates a new instance of ApplicationWatcher.
//
//   - kubeCfg is the Kubernetes configuration.
//   - vcsToArgoMap is the mapping between VCS and Argo applications.
//   - cfg is the server configuration.
func NewApplicationWatcher(ctr container.Container, ctx context.Context) (*ApplicationWatcher, error) {
	if ctr.KubeClientSet == nil {
		return nil, fmt.Errorf("kubeCfg cannot be nil")
	}
	ctrl := ApplicationWatcher{
		applicationClientset: appclientset.NewForConfigOrDie(ctr.KubeClientSet.Config()),
		vcsToArgoMap:         ctr.VcsToArgoMap,
	}

	appInformer, appLister := ctrl.newApplicationInformerAndLister(time.Second*30, ctr.Config)

	ctrl.appInformer = appInformer
	ctrl.appLister = appLister

	return &ctrl, nil
}

// HasSynced reports whether the underlying informer has completed its
// initial list. Until this returns true, VcsToArgoMap doesn't reflect the
// real cluster state and webhook checks would silently miss apps. Used by
// the HTTP readiness probe.
func (ctrl *ApplicationWatcher) HasSynced() bool {
	if ctrl == nil || ctrl.appInformer == nil {
		return false
	}
	return ctrl.appInformer.HasSynced()
}

// Run starts the Application CRD controller.
func (ctrl *ApplicationWatcher) Run(ctx context.Context, processors int) {
	runInformer(ctx, "Application", ctrl.appInformer)
}

// onAdd is the function executed when the informer notifies the
// presence of a new Application in the namespace
func (ctrl *ApplicationWatcher) onApplicationAdded(obj any) {
	app, ok := canProcessApp(obj)
	if !ok {
		return
	}
	log.Info().Str("key", objectKey(obj, "appwatcher", "added")).Msg("appwatcher: onApplicationAdded")
	ctrl.vcsToArgoMap.AddApp(app)
}

func (ctrl *ApplicationWatcher) onApplicationUpdated(old, new any) {
	newApp, newOk := canProcessApp(new)
	oldApp, oldOk := canProcessApp(old)
	if !newOk || !oldOk {
		return
	}

	key := objectKey(new, "appwatcher", "updated")

	// We want to update when any of Source or Sources parameters has changed
	if !reflect.DeepEqual(oldApp.Spec.Source, newApp.Spec.Source) || !reflect.DeepEqual(oldApp.Spec.Sources, newApp.Spec.Sources) {
		log.Info().Str("key", key).Msg("appwatcher: onApplicationUpdated")
		ctrl.vcsToArgoMap.UpdateApp(old.(*appv1alpha1.Application), new.(*appv1alpha1.Application))
	}

}

func (ctrl *ApplicationWatcher) onApplicationDeleted(obj any) {
	app, ok := canProcessApp(obj)
	if !ok {
		return
	}
	log.Info().Str("key", objectKey(obj, "appwatcher", "deleted")).Msg("appwatcher: onApplicationDeleted")
	ctrl.vcsToArgoMap.DeleteApp(app)
}

// isAppNamespaceAllowed is used by both the ApplicationWatcher and the ApplicationSetWatcher
func isAppNamespaceAllowed(namespace string, cfg config.ServerConfig) bool {
	return namespace == cfg.ArgoCDNamespace || glob.MatchStringInList(cfg.AdditionalAppsNamespaces, namespace, glob.REGEXP)
}

/*
newApplicationInformerAndLister, is part of the ApplicationWatcher struct. It sets up a Kubernetes SharedIndexInformer
and a Lister for Argo CD Applications.

A SharedIndexInformer is used to watch changes to a specific type of Kubernetes resource in an efficient manner.
It significantly reduces the load on the Kubernetes API server by sharing and caching watches between all controllers
that need to observe the object.

newApplicationInformerAndLister use the data from the informer's cache to provide a read-optimized view of the cache which reduces
the load on the API Server and hides some complexity.
*/
func (ctrl *ApplicationWatcher) newApplicationInformerAndLister(refreshTimeout time.Duration, cfg config.ServerConfig) (cache.SharedIndexInformer, applisters.ApplicationLister) {
	apps := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(watchNamespace(cfg))
	informer := newAllowedNamespacesInformer(cfg, &appv1alpha1.Application{}, refreshTimeout,
		func(ctx context.Context, options metav1.ListOptions) (apiruntime.Object, error) {
			return apps.List(ctx, options)
		},
		apps.Watch,
		cache.ResourceEventHandlerFuncs{
			AddFunc:    ctrl.onApplicationAdded,
			UpdateFunc: ctrl.onApplicationUpdated,
			DeleteFunc: ctrl.onApplicationDeleted,
		},
	)
	return informer, applisters.NewApplicationLister(informer.GetIndexer())
}

func canProcessApp(obj any) (*appv1alpha1.Application, bool) {
	app, ok := obj.(*appv1alpha1.Application)
	if !ok {
		return nil, false
	}

	if src := app.Spec.Source; src != nil {
		if isGitRepo(src.RepoURL) {
			return app, true
		}
	}

	for _, src := range app.Spec.Sources {
		if isGitRepo(src.RepoURL) {
			return app, true
		}
	}

	return app, false
}

func isGitRepo(url string) bool {
	return strings.Contains(url, "gitlab.com") || strings.Contains(url, "github.com")
}
