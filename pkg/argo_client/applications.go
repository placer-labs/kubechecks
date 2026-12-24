package argo_client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/applicationset"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/cluster"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/telemetry"
)

var tracer = otel.Tracer("pkg/argo_client")

var ErrNoVersionFound = errors.New("no kubernetes version found")

// GetApplicationByName takes a context and a name, then queries the Argo Application client to retrieve the Application with the specified name.
// It returns the found Application and any error encountered during the process.
// If successful, the Application client connection is closed before returning.
func (a *ArgoClient) GetApplicationByName(ctx context.Context, name string) (*v1alpha1.Application, error) {
	return callArgo(ctx, "GetApplicationByName", a.GetApplicationClient,
		"Argo Get Application error", "failed to retrieve the application",
		func(ctx context.Context, c application.ApplicationServiceClient) (*v1alpha1.Application, error) {
			return c.Get(ctx, &application.ApplicationQuery{Name: &name})
		})
}

// GetKubernetesVersionByApplication is a method on the ArgoClient struct that takes a context and an application name as parameters,
// and returns the Kubernetes version of the destination cluster where the specified application is running.
// It returns an error if the application or cluster information cannot be retrieved.
func (a *ArgoClient) GetKubernetesVersionByApplication(ctx context.Context, app v1alpha1.Application) (string, error) {
	ctx, span := tracer.Start(ctx, "GetKubernetesVersionByApplicationName")
	defer span.End()

	// Get destination cluster
	// Some app specs have a Name defined, some have a Server defined, some have both, take a valid one and use it
	log.Debug().Caller().Msgf("for appname %s, server dest says: %s and name dest says: %s", app.Name, app.Spec.Destination.Server, app.Spec.Destination.Name)
	var clusterRequest *cluster.ClusterQuery
	if app.Spec.Destination.Server != "" {
		clusterRequest = &cluster.ClusterQuery{Server: app.Spec.Destination.Server}
	} else {
		clusterRequest = &cluster.ClusterQuery{Name: app.Spec.Destination.Name}
	}

	// Get cluster client
	clusterCloser, clusterClient, err := a.GetClusterClient(ctx)
	if err != nil {
		return "", err
	}
	defer pkg.WithErrorLogging(clusterCloser.Close, "failed to close cluster connection")

	// Get cluster
	clusterResponse, err := clusterClient.Get(ctx, clusterRequest)
	if err != nil {
		telemetry.SetError(span, err, "Argo Get Cluster error")
		return "", fmt.Errorf("failed to retrieve the destination Kubernetes cluster: %w", err)
	}

	// Get Kubernetes version
	version := clusterResponse.Info.GetKubeVersion()

	// cleanup trailing "+"
	version = strings.TrimSuffix(version, "+")

	version = strings.TrimSpace(version)
	if version == "" {
		return "", ErrNoVersionFound
	}

	return version, nil
}

// GetApplicationsByLabels takes a context and a labelselector, then queries the Argo Application client to retrieve the Applications with the specified label.
// It returns the found ApplicationList and any error encountered during the process.
// If successful, the Application client connection is closed before returning.
func (a *ArgoClient) GetApplicationsByLabels(ctx context.Context, labels string) (*v1alpha1.ApplicationList, error) {
	return callArgo(ctx, "GetApplicationsByLabels", a.GetApplicationClient,
		"Argo List Application error", "failed to retrieve applications from labels",
		func(ctx context.Context, c application.ApplicationServiceClient) (*v1alpha1.ApplicationList, error) {
			return c.List(ctx, &application.ApplicationQuery{Selector: &labels})
		})
}

// GetApplicationsByAppset takes a context and an appset, then queries the Argo Application client to retrieve the Applications managed by the appset
// It returns the found ApplicationList and any error encountered during the process.
func (a *ArgoClient) GetApplicationsByAppset(ctx context.Context, name string) (*v1alpha1.ApplicationList, error) {
	appsetLabelSelector := "argocd.argoproj.io/application-set-name=" + name
	return a.GetApplicationsByLabels(ctx, appsetLabelSelector)
}

func (a *ArgoClient) GetApplications(ctx context.Context) (*v1alpha1.ApplicationList, error) {
	return callArgo(ctx, "GetApplications", a.GetApplicationClient,
		"Argo List All Applications error", "failed to list applications",
		func(ctx context.Context, c application.ApplicationServiceClient) (*v1alpha1.ApplicationList, error) {
			return c.List(ctx, new(application.ApplicationQuery))
		})
}

func (a *ArgoClient) GetApplicationSets(ctx context.Context) (*v1alpha1.ApplicationSetList, error) {
	// The span keeps its historical name.
	return callArgo(ctx, "GetApplications", a.GetApplicationSetClient,
		"Argo List All Application Sets error", "failed to list application sets",
		func(ctx context.Context, c applicationset.ApplicationSetServiceClient) (*v1alpha1.ApplicationSetList, error) {
			return c.List(ctx, new(applicationset.ApplicationSetListQuery))
		})
}

// callArgo runs one Argo CD API call in a span, on a client it opens and
// closes. A failure is recorded on the span as spanErr and returned wrapped
// in msg.
func callArgo[C, R any](
	ctx context.Context,
	spanName string,
	open func(context.Context) (io.Closer, C, error),
	spanErr, msg string,
	call func(context.Context, C) (R, error),
) (R, error) {
	ctx, span := tracer.Start(ctx, spanName)
	defer span.End()

	var zero R
	closer, client, err := open(ctx)
	if err != nil {
		return zero, err
	}
	defer pkg.WithErrorLogging(closer.Close, "failed to close connection")

	resp, err := call(ctx, client)
	if err != nil {
		telemetry.SetError(span, err, spanErr)
		return zero, fmt.Errorf("%s: %w", msg, err)
	}
	return resp, nil
}
