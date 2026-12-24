package app_watcher

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	"github.com/zapier/kubechecks/pkg/config"
)

// watchNamespace is the namespace the informers list and watch: Argo CD's
// own, or all of them when apps may live in additional namespaces.
func watchNamespace(cfg config.ServerConfig) string {
	if len(cfg.AdditionalAppsNamespaces) > 0 {
		return ""
	}
	return cfg.ArgoCDNamespace
}

// newAllowedNamespacesInformer builds an informer over list and watch that
// keeps only objects in namespaces the configuration enables.
func newAllowedNamespacesInformer(
	cfg config.ServerConfig,
	objType apiruntime.Object,
	refreshTimeout time.Duration,
	list func(ctx context.Context, options metav1.ListOptions) (apiruntime.Object, error),
	watchFn func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error),
	handlers cache.ResourceEventHandlerFuncs,
) cache.SharedIndexInformer {
	informer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (apiruntime.Object, error) {
				objList, err := list(ctx, options)
				if err != nil {
					return nil, err
				}
				return objList, keepAllowedNamespaces(objList, cfg)
			},
			WatchFuncWithContext: watchFn,
		},
		objType,
		refreshTimeout,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
	)
	if _, err := informer.AddEventHandler(handlers); err != nil {
		log.Error().Err(err).Msg("failed to add event handler")
	}
	return informer
}

// keepAllowedNamespaces removes the items of a list object whose namespace
// the configuration doesn't enable.
func keepAllowedNamespaces(list apiruntime.Object, cfg config.ServerConfig) error {
	items, err := meta.ExtractList(list)
	if err != nil {
		return err
	}
	kept := make([]apiruntime.Object, 0, len(items))
	for _, item := range items {
		obj, err := meta.Accessor(item)
		if err != nil {
			return err
		}
		if isAppNamespaceAllowed(obj.GetNamespace(), cfg) {
			kept = append(kept, item)
		}
	}
	return meta.SetList(list, kept)
}

// runInformer runs informer until ctx is done.
func runInformer(ctx context.Context, name string, informer cache.SharedIndexInformer) {
	log.Info().Msgf("starting %s Controller", name)

	defer runtime.HandleCrash()

	go informer.Run(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		log.Error().Msg("Timed out waiting for caches to sync")
		return
	}

	<-ctx.Done()
}

// objectKey is the namespace/name key of an informer object, for logs.
func objectKey(obj any, prefix, event string) string {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		log.Warn().Err(err).Msgf("%s: could not get key for %s object", prefix, event)
	}
	return key
}
