package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/zapier/kubechecks/pkg/config"
)

// serviceAccountNamespace holds the namespace of the pod's service account.
const serviceAccountNamespace = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// newLeaseLock returns the Lease the replicas elect a leader with. It lives in
// the cluster the pods run in, which need not be the one kubechecks reads
// Argo CD from, so it uses the in-cluster config rather than
// kubernetes-config.
func newLeaseLock(cfg config.ServerConfig) (resourcelock.Interface, error) {
	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("leader election needs to run in a cluster: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create the lease client: %w", err)
	}
	namespace := cfg.LeaderElectionNamespace
	if namespace == "" {
		b, err := os.ReadFile(serviceAccountNamespace)
		if err != nil {
			return nil, fmt.Errorf("failed to read the pod's namespace, set leader-election-namespace: %w", err)
		}
		namespace = strings.TrimSpace(string(b))
	}
	identity, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed to read the pod name: %w", err)
	}
	name := cmp.Or(cfg.LeaderElectionLeaseName, "kubechecks")
	if namespace == "" {
		return nil, errors.New("leader election needs a namespace")
	}
	return resourcelock.New(resourcelock.LeasesResourceLock, namespace, name,
		clientset.CoreV1(), clientset.CoordinationV1(), resourcelock.ResourceLockConfig{Identity: identity})
}
