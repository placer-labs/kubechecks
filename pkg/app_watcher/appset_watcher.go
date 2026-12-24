package app_watcher

import (
	"context"
	"fmt"
	"reflect"
	"time"

	appv1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned"
	applisters "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
	"github.com/rs/zerolog/log"
	"github.com/zapier/kubechecks/pkg/appdir"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
)

// ApplicationSetWatcher is the controller that watches ArgoCD Application resources via the Kubernetes API
type ApplicationSetWatcher struct {
	applicationClientset appclientset.Interface
	appInformer          cache.SharedIndexInformer
	appLister            applisters.ApplicationSetLister

	vcsToArgoMap appdir.VcsToArgoMap
}

// NewApplicationSetWatcher creates new instance of ApplicationWatcher.
func NewApplicationSetWatcher(ctr container.Container, ctx context.Context) (*ApplicationSetWatcher, error) {
	if ctr.KubeClientSet == nil {
		return nil, fmt.Errorf("kubeCfg cannot be nil")
	}
	ctrl := ApplicationSetWatcher{
		applicationClientset: appclientset.NewForConfigOrDie(ctr.KubeClientSet.Config()),
		vcsToArgoMap:         ctr.VcsToArgoMap,
	}

	appInformer, appLister := ctrl.newApplicationSetInformerAndLister(time.Second*30, ctr.Config)

	ctrl.appInformer = appInformer
	ctrl.appLister = appLister

	return &ctrl, nil
}

// HasSynced reports whether the underlying informer has completed its
// initial list. Used by the HTTP readiness probe.
func (ctrl *ApplicationSetWatcher) HasSynced() bool {
	if ctrl == nil || ctrl.appInformer == nil {
		return false
	}
	return ctrl.appInformer.HasSynced()
}

// Run starts the ApplicationSet CRD controller.
func (ctrl *ApplicationSetWatcher) Run(ctx context.Context) {
	runInformer(ctx, "ApplicationSet", ctrl.appInformer)
}

func (ctrl *ApplicationSetWatcher) newApplicationSetInformerAndLister(refreshTimeout time.Duration, cfg config.ServerConfig) (cache.SharedIndexInformer, applisters.ApplicationSetLister) {
	appSets := ctrl.applicationClientset.ArgoprojV1alpha1().ApplicationSets(watchNamespace(cfg))
	informer := newAllowedNamespacesInformer(cfg, &appv1alpha1.ApplicationSet{}, refreshTimeout,
		func(ctx context.Context, options metav1.ListOptions) (apiruntime.Object, error) {
			return appSets.List(ctx, options)
		},
		appSets.Watch,
		cache.ResourceEventHandlerFuncs{
			AddFunc:    ctrl.onApplicationSetAdded,
			UpdateFunc: ctrl.onApplicationSetUpdated,
			DeleteFunc: ctrl.onApplicationSetDeleted,
		},
	)
	return informer, applisters.NewApplicationSetLister(informer.GetIndexer())
}

// onAdd is the function executed when the informer notifies the
// presence of a new Application in the namespace
func (ctrl *ApplicationSetWatcher) onApplicationSetAdded(obj any) {
	appSet, ok := canProcessAppSet(obj)
	if !ok {
		return
	}
	log.Info().Str("key", objectKey(obj, "appsetwatcher", "added")).Msg("appsetwatcher: onApplicationAdded")
	ctrl.vcsToArgoMap.AddAppSet(appSet)
}

func (ctrl *ApplicationSetWatcher) onApplicationSetUpdated(old, new any) {
	newApp, newOk := canProcessAppSet(new)
	oldApp, oldOk := canProcessAppSet(old)
	if !newOk || !oldOk {
		return
	}

	key := objectKey(new, "appsetwatcher", "updated")

	// We want to update when any of Source or Sources parameters has changed
	if !reflect.DeepEqual(oldApp.Spec.Template.Spec.GetSource(), newApp.Spec.Template.Spec.GetSource()) || !reflect.DeepEqual(oldApp.Spec.Template.Spec.GetSources(), newApp.Spec.Template.Spec.GetSources()) {
		log.Info().Str("key", key).Msg("appsetwatcher: onApplicationSetUpdated")
		ctrl.vcsToArgoMap.UpdateAppSet(old.(*appv1alpha1.ApplicationSet), new.(*appv1alpha1.ApplicationSet))
	}

}

func (ctrl *ApplicationSetWatcher) onApplicationSetDeleted(obj any) {
	app, ok := canProcessAppSet(obj)
	if !ok {
		return
	}
	log.Info().Str("key", objectKey(obj, "appsetwatcher", "deleted")).Msg("appsetwatcher: onApplicationSetDeleted")
	ctrl.vcsToArgoMap.DeleteAppSet(app)
}
func canProcessAppSet(obj any) (*appv1alpha1.ApplicationSet, bool) {
	app, ok := obj.(*appv1alpha1.ApplicationSet)
	if !ok {
		return nil, false
	}

	for _, src := range app.Spec.Template.Spec.GetSources() {
		if isGitRepo(src.RepoURL) {
			return app, true
		}
	}

	if isGitRepo(app.Spec.Template.Spec.GetSource().RepoURL) {
		return app, true
	}

	return app, false
}
