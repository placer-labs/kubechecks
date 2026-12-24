package argo_client

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/settings"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/zapier/kubechecks/pkg"
)

// Values of the path label on kubechecks_get_manifests_path_total.
const (
	manifestsPathAPI        = "api"
	manifestsPathRepoServer = "repo_server"
)

// manifestsAPIEligible reports whether Argo CD's ApplicationService.GetManifestsWithFiles
// can render this source, and if not, why. The API server renders the
// Application's stored source with the uploaded files: it has no multi-source
// or ref-source support, and it cannot fetch charts from a Helm registry.
func manifestsAPIEligible(app v1alpha1.Application, source v1alpha1.ApplicationSource) (bool, string) {
	switch {
	case app.Spec.HasMultipleSources():
		return false, "multi-source application"
	case isExternalHelmChart(source):
		return false, "external Helm chart"
	case source.Helm != nil && hasRefValueFile(source.Helm.ValueFiles):
		return false, "Helm value file from a ref source"
	}
	return true, ""
}

func hasRefValueFile(valueFiles []string) bool {
	for _, f := range valueFiles {
		if strings.HasPrefix(f, "$") {
			return true
		}
	}
	return false
}

// storedAppMatches reports whether the Application stored in Argo CD renders the
// same source as the one kubechecks was asked to check. The API server ignores
// the client's spec, so an Application generated from a changed ApplicationSet,
// or one whose spec differs from the cluster's for any other reason, has to go
// to the repo-server with kubechecks' own request.
func storedAppMatches(stored *v1alpha1.Application, app v1alpha1.Application, source v1alpha1.ApplicationSource) bool {
	if stored.Spec.HasMultipleSources() {
		return false
	}
	return equality.Semantic.DeepEqual(stored.Spec.GetSource(), source) &&
		equality.Semantic.DeepEqual(stored.Spec.Destination, app.Spec.Destination) &&
		stored.Spec.Project == app.Spec.Project
}

// hasCoreSecret reports whether any manifest is a core v1 Secret. The API server
// replaces Secret data with Argo CD's "++++++++" placeholder, which the
// repo-server path does not, so such output is not used.
func hasCoreSecret(manifests []string) bool {
	for _, m := range manifests {
		var tm struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(m), &tm); err != nil {
			continue
		}
		if tm.APIVersion == "v1" && tm.Kind == "Secret" {
			return true
		}
	}
	return false
}

// errManifestsAPIPermission explains a PermissionDenied from the Argo CD API.
// With a project in the request, Argo CD answers NotFound for a missing
// Application, so PermissionDenied means the token lacks the permission.
func errManifestsAPIPermission(app v1alpha1.Application, err error) error {
	return fmt.Errorf("the Argo CD API denied `applications, get` on %s/%s to the kubechecks token; "+
		"grant it (p, <role>, applications, get, %s/*, allow) or set --argocd-manifests-via-api=false: %w",
		app.Spec.Project, app.Name, app.Spec.Project, err)
}

// generateManifestsViaAPI renders a single-source Application through Argo CD's
// ApplicationService.GetManifestsWithFiles, the API `argocd app manifests --local`
// and `argocd app diff --server-side-generate` use. The API server checks the
// token's `get` permission on the Application, builds the repo-server request
// (cluster version and API resources, Helm repositories and credentials,
// Kustomize settings, tracking method) and proxies the files.
//
// ok is false, with a nil error, when the result would not match the repo-server
// path; the caller then falls back to it. file must hold the tgz that
// checksum describes.
func (a *ArgoClient) generateManifestsViaAPI(ctx context.Context, app v1alpha1.Application, source v1alpha1.ApplicationSource, file *os.File, checksum string) (manifests []string, ok bool, err error) {
	logger := log.With().Str("app", app.Name).Logger()

	if eligible, reason := manifestsAPIEligible(app, source); !eligible {
		logger.Debug().Caller().Str("reason", reason).Msg("rendering through the repo-server")
		return nil, false, nil
	}

	closer, appClient, err := a.GetApplicationClient(ctx)
	if err != nil {
		return nil, false, err
	}
	defer pkg.WithErrorLogging(closer.Close, "failed to close connection")

	query := &application.ApplicationQuery{Name: &app.Name}
	if app.Namespace != "" {
		query.AppNamespace = &app.Namespace
	}
	if app.Spec.Project != "" {
		query.Projects = []string{app.Spec.Project}
	}
	stored, err := appClient.Get(ctx, query)
	switch status.Code(err) {
	case codes.OK:
	case codes.NotFound:
		logger.Debug().Caller().Msg("application not in Argo CD; rendering through the repo-server")
		return nil, false, nil
	case codes.PermissionDenied:
		return nil, false, errManifestsAPIPermission(app, err)
	default:
		return nil, false, fmt.Errorf("failed to get application: %w", err)
	}
	if !storedAppMatches(stored, app, source) {
		logger.Debug().Caller().Msg("application spec differs from Argo CD's; rendering through the repo-server")
		return nil, false, nil
	}

	// GetManifestsWithFiles leaves the installation id out of its request (the
	// unary GetManifests sends it), so the tracking annotations would differ.
	settingsCloser, settingsClient, err := a.GetSettingsClient(ctx)
	if err != nil {
		return nil, false, err
	}
	defer pkg.WithErrorLogging(settingsCloser.Close, "failed to close connection")
	argoSettings, err := settingsClient.Get(ctx, &settings.SettingsQuery{})
	if err != nil {
		return nil, false, fmt.Errorf("failed to get settings: %w", err)
	}
	if argoSettings.GetInstallationID() != "" {
		logger.Debug().Caller().Msg("Argo CD installation id set; rendering through the repo-server")
		return nil, false, nil
	}

	// manifeststream.SendApplicationManifestQueryWithFiles would compress the
	// directory again without kubechecks' .git exclusion, so send the same
	// header and chunks it does over the generated stream client.
	stream, err := appClient.GetManifestsWithFiles(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("failed to open manifests stream: %w", err)
	}
	header := &application.ApplicationManifestQueryWithFiles{Name: &app.Name, Checksum: &checksum}
	if app.Namespace != "" {
		header.AppNamespace = &app.Namespace
	}
	if app.Spec.Project != "" {
		header.Project = &app.Spec.Project
	}
	if err := stream.Send(&application.ApplicationManifestQueryWithFilesWrapper{
		Part: &application.ApplicationManifestQueryWithFilesWrapper_Query{Query: header},
	}); err != nil {
		return nil, false, fmt.Errorf("failed to send manifests query: %w", err)
	}
	if err := sendFile(ctx, file, func(chunk []byte) error {
		return stream.Send(&application.ApplicationManifestQueryWithFilesWrapper{
			Part: &application.ApplicationManifestQueryWithFilesWrapper_Chunk{Chunk: &application.FileChunk{Chunk: chunk}},
		})
	}); err != nil {
		return nil, false, fmt.Errorf("failed to send manifest stream file: %w", err)
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			return nil, false, errManifestsAPIPermission(app, err)
		}
		return nil, false, fmt.Errorf("failed to generate manifests through the Argo CD API: %w", err)
	}

	if hasCoreSecret(resp.Manifests) {
		logger.Debug().Caller().Msg("output has a Secret, which the API masks; rendering through the repo-server")
		return nil, false, nil
	}

	logger.Debug().Caller().Msg("generated manifests through the Argo CD API")
	return resp.Manifests, true, nil
}
