package argo_client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/cluster"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/project"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/settings"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/tgzstream"
	"github.com/rs/zerolog/log"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/git"
	"github.com/zapier/kubechecks/pkg/helmchart"
	"github.com/zapier/kubechecks/pkg/kustomize"
	"github.com/zapier/kubechecks/pkg/vcs"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

type getRepo func(ctx context.Context, cloneURL string, branchName string) (*git.Repo, error)

func (a *ArgoClient) GetManifests(ctx context.Context, name string, app v1alpha1.Application, pullRequest vcs.PullRequest, getRepo getRepo) ([]string, error) {
	ctx, span := tracer.Start(ctx, "GetManifests")
	defer span.End()

	log.Debug().Caller().Str("name", name).Msg("GetManifests")

	start := time.Now()
	defer func() {
		duration := time.Since(start)
		getManifestsDuration.WithLabelValues(name).Observe(duration.Seconds())
	}()

	app, contentRefs, refs := sourcesToRender(app, pullRequest)

	var manifests []string
	for _, source := range contentRefs {
		moreManifests, err := a.generateManifests(ctx, app, source, refs, pullRequest, getRepo)
		if err != nil {
			return nil, fmt.Errorf("failed to generate manifests: %w", err)
		}
		manifests = append(manifests, moreManifests...)
	}

	getManifestsSuccess.WithLabelValues(name).Inc()
	return manifests, nil
}

// sourcesToRender deep-copies app and splits the copy's sources with
// preprocessSources. Rendering rewrites the sources in place (packageApp
// replaces $ref value files with paths into the package), and app usually
// comes from the shared VcsToArgoMap, so rendering the original would
// corrupt it for every later check.
func sourcesToRender(app v1alpha1.Application, pullRequest vcs.PullRequest) (v1alpha1.Application, []v1alpha1.ApplicationSource, []v1alpha1.ApplicationSource) {
	app = *app.DeepCopy()
	contentRefs, refs := preprocessSources(&app, pullRequest)
	return app, contentRefs, refs
}

// preprocessSources splits the content sources from the ref sources, and transforms source refs that point at the pull
// request's base into refs that point at the pull request's head. This is necessary to generate manifests based on what
// the world will look like _after_ the branch gets merged in.
func preprocessSources(app *v1alpha1.Application, pullRequest vcs.PullRequest) ([]v1alpha1.ApplicationSource, []v1alpha1.ApplicationSource) {
	if !app.Spec.HasMultipleSources() {
		return []v1alpha1.ApplicationSource{app.Spec.GetSource()}, nil
	}

	// collect all ref sources, map by name
	var contentSources []v1alpha1.ApplicationSource
	var refSources []v1alpha1.ApplicationSource

	for _, source := range app.Spec.Sources {
		if source.Ref == "" {
			contentSources = append(contentSources, source)
			continue
		}

		/*
			This is to make sure that the respository server understands where to pull the values.yaml file from.

			Or put differently:

			| PR Repo   | PR Base     | PR Target | Ref Repo  | Ref Target |                                                                                                 |
			| --------- | ----------- | --------- | --------- | ---------- | ----------------------------------------------------------------------------------------------- |
			| repo1.git | new-feature | main      | repo1.git | main       | need to change main to new-feature for preview, as the base will become the target after merge. |
			| repo1.git | new-feature | main      | repo2.git | main       | no change, ref source refers to a different repository unaffected by the pull request           |
			| repo1.git | new-feature | main      | repo1.git | staging    | no change, ref source refers to a different branch than the pull request                        |
		*/
		if pkg.AreSameRepos(source.RepoURL, pullRequest.CloneURL) {
			if source.TargetRevision == pullRequest.BaseRef {
				source.TargetRevision = pullRequest.HeadRef
			}
		}

		refSources = append(refSources, source)
	}

	return contentSources, refSources
}

// isExternalHelmChart returns true when a source refers to a Helm chart that is
// fetched directly from a Helm registry (OCI or HTTPS), not from a Git repository.
// Such sources cannot be git-cloned; ArgoCD's repo-server is responsible for
// pulling the chart using its own credentials and OCI support.
func isExternalHelmChart(source v1alpha1.ApplicationSource) bool {
	// source.Chart is only set for Helm chart sources (not git-path sources)
	if source.Chart == "" {
		return false
	}
	// OCI registries with explicit oci:// scheme
	if strings.HasPrefix(source.RepoURL, "oci://") {
		return true
	}
	// HTTPS Helm repos: no .git suffix and no source path means it is a plain
	// Helm repository URL (e.g. https://charts.example.io)
	if strings.HasPrefix(source.RepoURL, "https://") && !strings.HasSuffix(source.RepoURL, ".git") && source.Path == "" {
		return true
	}
	// OCI registry shorthand without scheme (e.g. "docker.io/envoyproxy",
	// "ghcr.io/org/charts"). ArgoCD accepts these for OCI Helm sources.
	// If Chart is set and the URL has no scheme and doesn't end in .git,
	// it's an OCI/Helm registry reference, not a git repo.
	if source.Chart != "" && !strings.Contains(source.RepoURL, "://") && !strings.HasSuffix(source.RepoURL, ".git") {
		return true
	}
	return false
}

// AppInstanceName returns the app instance name exactly as Argo CD records it in
// resource tracking ids. Under apps-in-any-namespace an Application living outside
// the Argo CD controller namespace is qualified as `<appNamespace>_<appName>`, so
// using the bare name stamps every manifest with a tracking id that disagrees
// with the live one and shows up as a spurious annotation diff. defaultNamespace
// (kubechecks' --argocd-api-namespace) is used when the settings do not name the
// controller namespace.
func AppInstanceName(app v1alpha1.Application, argoSettings *settings.Settings, defaultNamespace string) string {
	controllerNamespace := argoSettings.GetControllerNamespace()
	if controllerNamespace == "" {
		controllerNamespace = defaultNamespace
	}
	return app.InstanceName(controllerNamespace)
}

// manifestRequestInputs holds what a repo-server ManifestRequest needs besides
// the app and source, gathered as argocd-server's ApplicationService.GetManifests
// gathers them.
type manifestRequestInputs struct {
	settings           *settings.Settings
	cluster            *v1alpha1.Cluster
	project            *v1alpha1.AppProject
	helmRepos          []*v1alpha1.Repository
	helmCreds          []*v1alpha1.RepoCreds
	helmOptions        *v1alpha1.HelmOptions
	kustomizeOptions   *v1alpha1.KustomizeOptions
	enabledSourceTypes map[string]bool
	refSources         v1alpha1.RefTargetRevisionMapping
	defaultNamespace   string
}

// newManifestRequest builds the repo-server request for one source of app the
// way argocd-server's ApplicationService.GetManifests does (server/application,
// Argo CD v3.6): same fields, Kustomize settings from the settings manager
// (the settings API leaves out the configured Kustomize versions), the
// manifest-generate-paths annotation, and HasMultipleSources from the app's own
// spec.
func newManifestRequest(app v1alpha1.Application, source v1alpha1.ApplicationSource, repo *v1alpha1.Repository, in manifestRequestInputs) *repoapiclient.ManifestRequest {
	return &repoapiclient.ManifestRequest{
		Repo:                            repo,
		Revision:                        source.TargetRevision,
		AppLabelKey:                     in.settings.AppLabelKey,
		AppName:                         AppInstanceName(app, in.settings, in.defaultNamespace),
		InstallationID:                  in.settings.GetInstallationID(),
		Namespace:                       app.Spec.Destination.Namespace,
		ApplicationSource:               &source,
		Repos:                           in.helmRepos,
		KustomizeOptions:                in.kustomizeOptions,
		KubeVersion:                     in.cluster.Info.ServerVersion,
		ApiVersions:                     in.cluster.Info.APIVersions,
		HelmRepoCreds:                   in.helmCreds,
		HelmOptions:                     in.helmOptions,
		TrackingMethod:                  in.settings.TrackingMethod,
		EnabledSourceTypes:              in.enabledSourceTypes,
		ProjectName:                     in.project.Name,
		ProjectSourceRepos:              in.project.Spec.SourceRepos,
		HasMultipleSources:              app.Spec.HasMultipleSources(),
		RefSources:                      in.refSources,
		AnnotationManifestGeneratePaths: app.GetAnnotation(v1alpha1.AnnotationKeyManifestGeneratePaths),
	}
}

// repositoryFor resolves the repository as Argo CD stores it, with its
// credentials and proxy. If that fails, the request goes out with the bare URL,
// as it always did before.
func repositoryFor(ctx context.Context, argoDB db.ArgoDB, repoURL, project string) *v1alpha1.Repository {
	repo, err := argoDB.GetRepository(ctx, repoURL, project)
	if err != nil {
		log.Warn().Err(err).Str("repoURL", repoURL).Msg("could not resolve repository credentials; proceeding without them")
		return &v1alpha1.Repository{Repo: repoURL}
	}
	return repo
}

// proxyOnly keeps only the repository's URL and proxy settings. The streamed
// files come from an unmerged pull request, and the repo-server hands the
// request's repository credentials to tools that run on them (kustomize
// remote bases, config management plugins), so they are not sent with it.
func proxyOnly(repo *v1alpha1.Repository) *v1alpha1.Repository {
	return &v1alpha1.Repository{Repo: repo.Repo, Proxy: repo.Proxy, NoProxy: repo.NoProxy}
}

// generateManifestForExternalChart handles manifest generation for external Helm chart
// sources (OCI registries and HTTPS Helm repos). Instead of streaming local files via
// GenerateManifestWithFiles, it calls GenerateManifest directly — the repo-server will
// fetch the chart from the registry using its own credentials and OCI/Helm support.
// This avoids needing a local copy of the chart and correctly handles chart dependencies.
func (a *ArgoClient) generateManifestForExternalChart(ctx context.Context, app v1alpha1.Application, source v1alpha1.ApplicationSource, refs []v1alpha1.ApplicationSource) ([]string, error) {
	clusterCloser, clusterClient, err := a.GetClusterClient(ctx)
	if err != nil {
		return nil, err
	}
	defer pkg.WithErrorLogging(clusterCloser.Close, "failed to close connection")

	clusterData, err := clusterClient.Get(ctx, &cluster.ClusterQuery{Name: app.Spec.Destination.Name, Server: app.Spec.Destination.Server})
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster: %w", err)
	}

	settingsCloser, settingsClient, err := a.GetSettingsClient(ctx)
	if err != nil {
		return nil, err
	}
	defer pkg.WithErrorLogging(settingsCloser.Close, "failed to close connection")

	argoSettings, err := settingsClient.Get(ctx, &settings.SettingsQuery{})
	if err != nil {
		return nil, fmt.Errorf("failed to get settings: %w", err)
	}

	settingsMgr, argoDB := a.argoSettings()

	helmRepos, err := argoDB.ListHelmRepositories(ctx)
	if err != nil {
		return nil, fmt.Errorf("error listing helm repositories: %w", err)
	}

	proj, err := func() (*v1alpha1.AppProject, error) {
		closer, projectClient, err := a.client.NewProjectClient()
		if err != nil {
			return nil, fmt.Errorf("failed to get project client: %w", err)
		}
		defer pkg.WithErrorLogging(closer.Close, "failed to close connection")
		return projectClient.Get(ctx, &project.ProjectQuery{Name: app.Spec.Project})
	}()
	if err != nil {
		return nil, fmt.Errorf("error getting app project: %w", err)
	}

	permittedHelmRepos, err := argo.GetPermittedRepos(proj, helmRepos)
	if err != nil {
		return nil, fmt.Errorf("error getting permitted helm repos: %w", err)
	}

	helmRepositoryCredentials, err := argoDB.GetAllHelmRepositoryCredentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("error getting helm repository credentials: %w", err)
	}
	permittedHelmCredentials, err := argo.GetPermittedReposCredentials(proj, helmRepositoryCredentials)
	if err != nil {
		return nil, fmt.Errorf("error getting permitted repos credentials: %w", err)
	}

	enabledSourceTypes, err := settingsMgr.GetEnabledSourceTypes()
	if err != nil {
		return nil, fmt.Errorf("error getting settings enabled source types: %w", err)
	}

	helmOptions, err := settingsMgr.GetHelmSettings()
	if err != nil {
		return nil, fmt.Errorf("error getting helm settings: %w", err)
	}

	sources := append([]v1alpha1.ApplicationSource{source}, refs...)
	refSources, err := argo.GetRefSources(ctx, sources, app.Spec.Project, argoDB.GetRepository, []string{})
	if err != nil {
		return nil, fmt.Errorf("failed to get ref sources: %w", err)
	}

	kustomizeOptions, err := settingsMgr.GetKustomizeSettings()
	if err != nil {
		return nil, fmt.Errorf("error getting kustomize settings: %w", err)
	}

	q := newManifestRequest(app, source, repositoryFor(ctx, argoDB, source.RepoURL, proj.Name), manifestRequestInputs{
		settings:           argoSettings,
		cluster:            clusterData,
		project:            proj,
		helmRepos:          permittedHelmRepos,
		helmCreds:          permittedHelmCredentials,
		helmOptions:        helmOptions,
		kustomizeOptions:   kustomizeOptions,
		enabledSourceTypes: enabledSourceTypes,
		refSources:         refSources,
		defaultNamespace:   a.cfg.ArgoCDNamespace,
	})

	repoClient, conn, err := a.createRepoServerClient()
	if err != nil {
		return nil, fmt.Errorf("error creating repo client: %w", err)
	}
	defer pkg.WithErrorLogging(conn.Close, "failed to close connection")

	log.Debug().Caller().Str("app", app.Name).Msg("calling GenerateManifest for external Helm chart")
	resp, err := repoClient.GenerateManifest(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("failed to generate manifests for external Helm chart %s: %w", app.Name, err)
	}
	return resp.Manifests, nil
}

// generateManifests generates an Application along with all of its files, and sends it to the ArgoCD
// Repository service to be transformed into raw kubernetes manifests. This allows us to take advantage of server
// configuration and credentials.
func (a *ArgoClient) generateManifests(ctx context.Context, app v1alpha1.Application, source v1alpha1.ApplicationSource, refs []v1alpha1.ApplicationSource, pullRequest vcs.PullRequest, getRepo func(ctx context.Context, cloneURL string, branchName string) (*git.Repo, error)) ([]string, error) {
	// The GenerateManifestWithFiles has some non-obvious rules due to assumptions that it makes:
	// 1. first source must be a non-ref source
	// 2. there must be one and only one non-ref source
	// 3. ref sources that match the pull requests' repo and target branch need to have their target branch swapped to the head branch of the pull request
	log.Info().Str("app", app.Name).Msg("generating manifests")

	// External Helm chart sources (OCI or HTTPS Helm repos) cannot be git-cloned.
	// Instead of streaming files via GenerateManifestWithFiles (which would require
	// a local copy of the chart), we delegate directly to GenerateManifest — the
	// repo-server will fetch the chart from the registry using its own credentials.
	if isExternalHelmChart(source) {
		log.Info().
			Str("app", app.Name).
			Str("repoURL", source.RepoURL).
			Str("chart", source.Chart).
			Msg("external Helm chart source detected; delegating to repo-server GenerateManifest")
		return a.generateManifestForExternalChart(ctx, app, source, refs)
	}

	clusterCloser, clusterClient, err := a.GetClusterClient(ctx)
	if err != nil {
		return nil, err
	}
	defer pkg.WithErrorLogging(clusterCloser.Close, "failed to close connection")

	clusterData, err := clusterClient.Get(ctx, &cluster.ClusterQuery{Name: app.Spec.Destination.Name, Server: app.Spec.Destination.Server})
	if err != nil {
		getManifestsFailed.WithLabelValues(app.Name).Inc()
		return nil, fmt.Errorf("failed to get cluster: %w", err)
	}

	settingsCloser, settingsClient, err := a.GetSettingsClient(ctx)
	if err != nil {
		return nil, err
	}
	defer pkg.WithErrorLogging(settingsCloser.Close, "failed to close connection")

	log.Debug().Caller().Str("app", app.Name).Msg("get settings")
	argoSettings, err := settingsClient.Get(ctx, &settings.SettingsQuery{})
	if err != nil {
		getManifestsFailed.WithLabelValues(app.Name).Inc()
		return nil, fmt.Errorf("failed to get settings: %w", err)
	}

	settingsMgr, argoDB := a.argoSettings()

	var packageDir string

	{
		repoTarget := source.TargetRevision
		if pkg.AreSameRepos(source.RepoURL, pullRequest.CloneURL) && areSameTargetRef(source.TargetRevision, pullRequest.BaseRef) {
			repoTarget = pullRequest.HeadRef
		}

		log.Debug().Caller().Str("app", app.Name).Msg("get repo")
		repo, err := getRepo(ctx, source.RepoURL, repoTarget)
		if err != nil {
			return nil, fmt.Errorf("failed to get repo: %w", err)
		}

		if a.cfg.ArgoCDSendFullRepository {
			log.Debug().Caller().Str("app", app.Name).Msg("sending full repository")
			packageDir = repo.Directory
		} else {
			log.Debug().Caller().Str("app", app.Name).Msg("packaging app")
			packageDir, err = packageApp(ctx, source, refs, repo, getRepo)
			if err != nil {
				return nil, fmt.Errorf("failed to package application: %w", err)
			}
			defer pkg.WithErrorLogging(func() error { return os.RemoveAll(packageDir) }, "failed to remove package dir")
		}
	}

	log.Debug().Caller().Str("app", app.Name).Msg("compressing files")

	exclude := []string{}
	if !a.cfg.ArgoCDIncludeDotGit {
		exclude = append(exclude, ".git")
	}

	f, filesWritten, checksum, err := tgzstream.CompressFiles(packageDir, []string{"*"}, exclude)
	if err != nil {
		return nil, fmt.Errorf("failed to compress files: %w", err)
	}
	defer tgzstream.CloseAndDelete(f)
	log.Debug().Caller().Str("app", app.Name).Msgf("%d files compressed", filesWritten)
	//if filesWritten == 0 {
	//	return nil, fmt.Errorf("no files to send")
	//}

	closer, projectClient, err := a.client.NewProjectClient()
	if err != nil {
		return nil, fmt.Errorf("failed to get project client: %w", err)
	}
	defer pkg.WithErrorLogging(closer.Close, "failed to close connection")

	proj, err := projectClient.Get(ctx, &project.ProjectQuery{Name: app.Spec.Project})
	if err != nil {
		return nil, fmt.Errorf("error getting app project: %w", err)
	}

	helmRepos, err := argoDB.ListHelmRepositories(ctx)
	if err != nil {
		return nil, fmt.Errorf("error listing helm repositories: %w", err)
	}
	permittedHelmRepos, err := argo.GetPermittedRepos(proj, helmRepos)
	if err != nil {
		return nil, fmt.Errorf("error retrieving permitted repos: %w", err)
	}
	helmRepositoryCredentials, err := argoDB.GetAllHelmRepositoryCredentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("error getting helm repository credentials: %w", err)
	}
	helmOptions, err := settingsMgr.GetHelmSettings()
	if err != nil {
		return nil, fmt.Errorf("error getting helm settings: %w", err)
	}
	permittedHelmCredentials, err := argo.GetPermittedReposCredentials(proj, helmRepositoryCredentials)
	if err != nil {
		return nil, fmt.Errorf("error getting permitted repos credentials: %w", err)
	}
	enabledSourceTypes, err := settingsMgr.GetEnabledSourceTypes()
	if err != nil {
		return nil, fmt.Errorf("error getting settings enabled source types: %w", err)
	}

	kustomizeOptions, err := settingsMgr.GetKustomizeSettings()
	if err != nil {
		return nil, fmt.Errorf("error getting kustomize settings: %w", err)
	}

	refSources, err := argo.GetRefSources(ctx, app.Spec.Sources, app.Spec.Project, argoDB.GetRepository, []string{})
	if err != nil {
		return nil, fmt.Errorf("failed to get ref sources: %w", err)
	}

	q := newManifestRequest(app, source, proxyOnly(repositoryFor(ctx, argoDB, source.RepoURL, proj.Name)), manifestRequestInputs{
		settings:           argoSettings,
		cluster:            clusterData,
		project:            proj,
		helmRepos:          permittedHelmRepos,
		helmCreds:          permittedHelmCredentials,
		helmOptions:        helmOptions,
		kustomizeOptions:   kustomizeOptions,
		enabledSourceTypes: enabledSourceTypes,
		refSources:         refSources,
		defaultNamespace:   a.cfg.ArgoCDNamespace,
	})

	// creating a new client forces grpc to create a new connection, which causes
	//the k8s load balancer to select a new pod, balancing requests among all repo-server pods.
	repoClient, conn, err := a.createRepoServerClient()
	if err != nil {
		return nil, fmt.Errorf("error creating repo client: %w", err)
	}
	defer pkg.WithErrorLogging(conn.Close, "failed to close connection")

	log.Debug().Caller().Str("app", app.Name).Msg("generating manifest with files")
	stream, err := repoClient.GenerateManifestWithFiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get manifests with files: %w", err)
	}
	defer pkg.WithErrorLogging(stream.CloseSend, "failed to close stream")

	log.Debug().Caller().Str("app", app.Name).Msg("sending request to repo server")
	if err := stream.Send(&repoapiclient.ManifestRequestWithFiles{
		Part: &repoapiclient.ManifestRequestWithFiles_Request{
			Request: q,
		},
	}); err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}

	log.Debug().Caller().Str("app", app.Name).Msg("sending metadata to repo server")
	if err := stream.Send(&repoapiclient.ManifestRequestWithFiles{
		Part: &repoapiclient.ManifestRequestWithFiles_Metadata{
			Metadata: &repoapiclient.ManifestFileMetadata{
				Checksum: checksum,
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("failed to send metadata: %w", err)
	}

	err = sendFile(ctx, f, func(chunk []byte) error {
		return stream.Send(&repoapiclient.ManifestRequestWithFiles{
			Part: &repoapiclient.ManifestRequestWithFiles_Chunk{
				Chunk: &repoapiclient.ManifestFileChunk{Chunk: chunk},
			},
		})
	})
	if err != nil {
		return nil, fmt.Errorf("failed to send manifest stream file: %w", err)
	}

	response, err := stream.CloseAndRecv()
	if err != nil {
		return nil, fmt.Errorf("failed to get response: %w", err)
	}

	log.Debug().Caller().Str("app", app.Name).Msg("finished generating manifests")
	return response.Manifests, nil
}

// copyDir copies src into dst, overwriting files and copying the content of
// symlinked files. os.CopyFS does neither: it fails with fs.ErrExist on files
// that are already there (processLocalHelmDependency copies charts into an
// already copied app dir) and recreates symlinks, which would dangle once a
// link pointing outside the app dir is packaged.
func copyDir(fs filesys.FileSystem, src, dst string) error {

	if !fs.Exists(dst) {
		// First create the destination root directory
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dst, err)
		}
	}

	return filepath.Walk(src, func(srcPath string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Skip root directory creation (already handled above)
		if srcPath == src {
			return nil
		}

		// Get relative path from source root
		relPath, err := filepath.Rel(src, srcPath)
		if err != nil {
			return fmt.Errorf("failed to get relative path for %s: %w", srcPath, err)
		}

		dstPath := filepath.Join(dst, relPath)

		// Handle directories
		if info.IsDir() {
			if err := os.MkdirAll(dstPath, 0o700); err != nil {
				return fmt.Errorf("failed to create directory %s: %w", dstPath, err)
			}
			return nil
		}

		// Handle regular files
		return copyFile(srcPath, dstPath)
	})
}

func copyFile(srcpath, dstpath string) error {
	dstdir := filepath.Dir(dstpath)
	if err := os.MkdirAll(dstdir, 0o700); err != nil {
		return fmt.Errorf("failed to make directories: %w", err)
	}

	r, err := os.Open(srcpath)
	if err != nil {
		return err
	}
	defer pkg.WithErrorLogging(r.Close, "failed to close file")

	w, err := os.Create(dstpath)
	if err != nil {
		return err
	}

	defer func() {
		// Report the error, if any, from Close, but do so
		// only if there isn't already an outgoing error.
		if c := w.Close(); err == nil {
			err = c
		}
	}()

	_, err = io.Copy(w, r)
	return err
}

// processLocalHelmDependency handles copying local helm dependencies to the temp directory
func processLocalHelmDependency(
	srcAppPath string,
	destAppDir string,
	dependencyPath string,
) error {
	// Remove the file:// prefix if present
	cleanPath := strings.TrimPrefix(dependencyPath, "file://")

	// Resolve the absolute path of the dependency
	absDepPath := filepath.Join(srcAppPath, cleanPath)

	// Create the destination path in the temp directory
	destDepPath := filepath.Join(destAppDir, cleanPath)

	// Create the charts directory if it doesn't exist
	if err := os.MkdirAll(destDepPath, os.ModePerm); err != nil {
		return fmt.Errorf("failed to create charts directory %s: %w", destDepPath, err)
	}

	// Copy the entire dependency directory
	log.Debug().Caller().Msgf("copying helm dependency from %s to %s", absDepPath, destDepPath)
	if err := copyDir(filesys.MakeFsOnDisk(), absDepPath, destDepPath); err != nil {
		return fmt.Errorf("failed to copy helm dependency from %s to %s: %w", absDepPath, destDepPath, err)
	}

	return nil
}

// packageApp packages an Argo CD application source and its dependencies into a temporary directory.
// It copies the source files and processes both Kustomize and Helm dependencies.
func packageApp(
	ctx context.Context,
	source v1alpha1.ApplicationSource,
	refs []v1alpha1.ApplicationSource,
	repo *git.Repo,
	getRepo getRepo,
) (string, error) {
	destDir, err := os.MkdirTemp("", "package-*")
	if err != nil {
		return "", fmt.Errorf("failed to make temp dir: %w", err)
	}
	packaged := false
	defer func() {
		if !packaged {
			pkg.WithErrorLogging(func() error { return os.RemoveAll(destDir) }, "failed to remove package dir")
		}
	}()

	fsIface := filesys.MakeFsOnDisk()

	destAppDir := filepath.Join(destDir, source.Path)
	srcAppPath := filepath.Join(repo.Directory, source.Path)
	sourceFS := os.DirFS(repo.Directory)

	// First copy the entire source directory
	if err := copyDir(fsIface, srcAppPath, destAppDir); err != nil {
		return "", fmt.Errorf("failed to copy base directory: %w", err)
	}

	// Process kustomization dependencies
	relKustPath := filepath.Join(source.Path, "kustomization.yaml")
	absKustPath := filepath.Join(destDir, relKustPath)
	if fsIface.Exists(absKustPath) {
		files, _, err := kustomize.ProcessKustomizationFile(sourceFS, relKustPath)
		if err != nil {
			return "", fmt.Errorf("failed to process kustomization dependencies: %w", err)
		}
		for _, file := range files {
			err := addFile(repo.Directory, destDir, file)
			if err != nil {
				return "", fmt.Errorf("failed to add file: %w", err)
			}
		}
	}

	// Process helm dependencies
	if source.Helm != nil {
		// Handle local helm dependencies from Chart.yaml
		chartPath := filepath.Join(srcAppPath, "Chart.yaml")
		if _, err := os.Stat(chartPath); err == nil {
			log.Debug().Caller().Str("chartPath", chartPath).Msg("processing helm dependencies")
			deps, err := helmchart.ParseDependencies(chartPath)
			if err != nil {
				return "", fmt.Errorf("failed to parse Chart.yaml: %w", err)
			}

			for _, dep := range deps {
				if strings.HasPrefix(dep.Repository, "file://") {
					log.Debug().Caller().Str("chartPath", chartPath).Msgf("processing local helm dependency %s", dep.Repository)
					if err := processLocalHelmDependency(srcAppPath, destAppDir, dep.Repository); err != nil {
						return "", fmt.Errorf("failed to process local helm dependency %s: %w", dep.Name, err)
					}
				}
			}
		}

		refsByName := make(map[string]v1alpha1.ApplicationSource)
		for _, ref := range refs {
			refsByName[ref.Ref] = ref
		}

		for index, valueFile := range source.Helm.ValueFiles {
			if strings.HasPrefix(valueFile, "$") {
				relPath, err := processValueReference(ctx, source, valueFile, refsByName, repo, getRepo, destDir, destAppDir)
				if err != nil {
					return "", err
				}

				source.Helm.ValueFiles[index] = relPath
				continue
			}

			if strings.Contains(valueFile, "://") {
				continue
			}

			if containsGlob(valueFile) {
				if err := copyGlobValueFiles(repo.Directory, destDir, srcAppPath, destAppDir, source, valueFile); err != nil {
					return "", err
				}
				continue
			}

			relPath, err := filepath.Rel(source.Path, valueFile)
			if err != nil {
				return "", fmt.Errorf("failed to calculate relative path: %w", err)
			}

			if !strings.HasPrefix(relPath, "../") {
				continue // this values file is already copied
			}

			src := filepath.Join(srcAppPath, valueFile)
			dst := filepath.Join(destAppDir, valueFile)
			if err = copyFile(src, dst); err != nil {
				if !ignoreValuesFileCopyError(source, valueFile, err) {
					return "", fmt.Errorf("failed to copy file: %q: %w", valueFile, err)
				}
			}
		}
	}

	packaged = true
	return destDir, nil
}

// processValueReference processes a Helm value file reference that starts with '$' and points to another source.
// It copies the referenced value file from the source repository to a temporary location and returns the relative path.
func processValueReference(
	ctx context.Context,
	source v1alpha1.ApplicationSource,
	valueFile string,
	refsByName map[string]v1alpha1.ApplicationSource,
	repo *git.Repo,
	getRepo getRepo,
	tempDir, tempAppDir string,
) (string, error) {
	refName, refPath, err := splitRefFromPath(valueFile)
	if err != nil {
		return "", fmt.Errorf("failed to parse value file: %w", err)
	}

	ref, ok := refsByName[refName]
	if !ok {
		return "", fmt.Errorf("value file %q points at missing ref %q", valueFile, refName)
	}

	refRepo := repo
	if !pkg.AreSameRepos(ref.RepoURL, repo.CloneURL) {
		refRepo, err = getRepo(ctx, ref.RepoURL, ref.TargetRevision)
		if err != nil {
			return "", fmt.Errorf("failed to clone repo: %q: %w", ref.RepoURL, err)
		}
	}

	src := filepath.Join(refRepo.Directory, refPath)
	dst := filepath.Join(tempDir, ".refs", refName, refPath)
	if err = copyFile(src, dst); err != nil {
		if !ignoreValuesFileCopyError(source, valueFile, err) {
			return "", fmt.Errorf("failed to copy referenced value file: %q: %w", valueFile, err)
		}
	}

	relPath, err := filepath.Rel(tempAppDir, dst)
	if err != nil {
		return "", fmt.Errorf("failed to find a relative path: %w", err)
	}
	return relPath, nil
}

func ignoreValuesFileCopyError(source v1alpha1.ApplicationSource, valueFile string, err error) bool {
	if errors.Is(err, os.ErrNotExist) && source.Helm.IgnoreMissingValueFiles {
		log.Debug().Caller().
			Str("valueFile", valueFile).
			Msg("ignore missing values file, because source.Helm.IgnoreMissingValueFiles is true")
		return true
	}

	return false
}

var valueRef = regexp.MustCompile(`^\$([^/]+)/(.*)$`)
var ErrInvalidSourceRef = errors.New("invalid value ref")

func splitRefFromPath(file string) (string, string, error) {
	match := valueRef.FindStringSubmatch(file)
	if match == nil {
		return "", "", ErrInvalidSourceRef
	}

	return match[1], match[2], nil
}

// sendFile streams file in 1 KiB chunks through send, as Argo CD's
// util/manifeststream does. Its sendFile is unexported and tied to the
// API-server message type, and its exported helpers compress the directory
// themselves without an exclusion list (kubechecks drops .git), so the loop
// lives here.
func sendFile(ctx context.Context, file *os.File, send func(chunk []byte) error) error {
	reader := bufio.NewReader(file)
	chunk := make([]byte, 1024)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("client stream context error: %w", err)
		}
		n, err := reader.Read(chunk)
		if n > 0 {
			if e := send(chunk[:n]); e != nil {
				return fmt.Errorf("error sending stream: %w", e)
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("buffer reader error: %w", err)
		}
	}
	return nil
}

func areSameTargetRef(ref1, ref2 string) bool {
	return ref1 == ref2
}
