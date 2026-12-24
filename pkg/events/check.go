package events

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/zapier/kubechecks/pkg/generator"
	"github.com/zapier/kubechecks/pkg/repo_config"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/affected_apps"
	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/git"
	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/vcs"
	"github.com/zapier/kubechecks/telemetry"
)

var tracer = otel.Tracer("pkg/events")

// AIReviewHardMaxApps is the absolute upper bound for AI reviews per MR/PR.
// Even if the user configures a higher value, this limit applies.
const AIReviewHardMaxApps = 50

// AIReviewChecker runs AI review for a single app.
// Defined here to avoid import cycles with pkg/checks/aireview.
type AIReviewChecker interface {
	Check(ctx context.Context, request checks.Request) (vcs.AIReviewResult, error)
	// AggregateReviews consolidates multiple per-app reviews into a single concise review.
	// Only called when multiple apps are reviewed. Returns consolidated text.
	AggregateReviews(ctx context.Context, appReviews map[string]string) (string, error)
}

// aiReviewAppResult holds the result of an AI review for a single app (used internally for aggregation).
type aiReviewAppResult struct {
	AppName     string
	Result      msg.Result
	Suggestions []vcs.ReviewSuggestion
}

type CheckEvent struct {
	fileList           []string // What files have changed in this PR/MR
	pullRequest        vcs.PullRequest
	logger             zerolog.Logger
	vcsNote            *msg.Message
	appSetSpecFindings []appSetSpecFinding
	aiNote             *msg.Message // separate comment for AI review

	affectedItems affected_apps.AffectedItems

	ctr             container.Container
	repoManager     repoManager
	processors      []checks.ProcessorEntry
	aiReviewChecker AIReviewChecker // runs separately, posts its own comment
	repoLock        sync.Mutex
	clonedRepos     map[repoKey]*git.Repo
	// managedRepos are the repos repoManager handed out, released when the check ends
	managedRepos []*git.Repo

	addedAppsSet     map[string]v1alpha1.Application
	addedAppsSetLock sync.Mutex

	aiReviewResults     []aiReviewAppResult
	aiReviewResultsLock sync.Mutex
	aiReviewCount       atomic.Int32 // atomic counter for AI reviews claimed
	aiReviewSkipped     atomic.Int32 // atomic counter for AI reviews skipped due to cap

	superseded     bool
	finalStatusSet bool
	// unsentStatus is the last final status whose API call failed, so settle
	// can retry that state rather than guess one.
	unsentStatus pkg.CommitState

	appsSent   int32
	appChannel chan *v1alpha1.Application
	wg         sync.WaitGroup
	generator  generator.AppsGenerator
	matcher    affected_apps.Matcher
}

type repoManager interface {
	Clone(ctx context.Context, cloneURL, branchName string) (*git.Repo, error)
	Release(ctx context.Context, repo *git.Repo)
}

func generateMatcher(ce *CheckEvent, repo *git.Repo) error {
	log.Debug().Caller().Msg("using the argocd matcher")
	m, err := affected_apps.NewArgocdMatcher(ce.ctr.VcsToArgoMap, repo, ce.pullRequest.DefaultBranch)
	if err != nil {
		return fmt.Errorf("failed to create argocd matcher: %w", err)
	}
	ce.matcher = m
	cfg, err := repo_config.LoadRepoConfig(repo.Directory)
	if err != nil {
		return fmt.Errorf("failed to load repo config: %w", err)
	} else if cfg != nil {
		log.Debug().Caller().Msg("using the config matcher")
		configMatcher := affected_apps.NewConfigMatcher(cfg, ce.ctr)
		ce.matcher = affected_apps.NewMultiMatcher(ce.matcher, configMatcher)
	}
	return nil
}

func NewCheckEvent(pullRequest vcs.PullRequest, ctr container.Container, repoManager repoManager, processors []checks.ProcessorEntry, aiReviewChecker AIReviewChecker) *CheckEvent {

	ce := &CheckEvent{
		addedAppsSet:    make(map[string]v1alpha1.Application),
		appChannel:      make(chan *v1alpha1.Application, ctr.Config.MaxQueueSize),
		ctr:             ctr,
		clonedRepos:     make(map[repoKey]*git.Repo),
		processors:      processors,
		aiReviewChecker: aiReviewChecker,
		pullRequest:     pullRequest,
		repoManager:     repoManager,
		generator:       generator.New(),
		logger: log.Logger.With().
			Str("repo", pullRequest.Name).
			Int("event_id", pullRequest.CheckID).
			Logger(),
	}

	return ce
}

func (ce *CheckEvent) UpdateListOfChangedFiles(ctx context.Context, repo *git.Repo) error {
	ctx, span := tracer.Start(ctx, "CheckEventGetListOfChangedFiles")
	defer span.End()

	files, err := repo.GetListOfChangedFiles(ctx)
	if err != nil {
		return err
	}

	ce.logger.Debug().Msgf("Changed files: %s", strings.Join(files, ","))
	ce.fileList = files
	return nil
}

type MatcherFn func(ce *CheckEvent, repo *git.Repo) error

// GenerateListOfAffectedApps walks the repo to find any apps or appsets impacted by the changes in the MR/PR.
func (ce *CheckEvent) GenerateListOfAffectedApps(ctx context.Context, repo *git.Repo, targetBranch string, initMatcherFn MatcherFn) error {
	_, span := tracer.Start(ctx, "GenerateListOfAffectedApps")
	defer span.End()
	var err error

	err = initMatcherFn(ce, repo)
	if err != nil {
		return fmt.Errorf("failed to create argocd matcher: %w", err)
	}

	// use the changed file path to get the list of affected apps
	// fileList is a list of changed files in the PR/MR, e.g. ["path/to/file1", "path/to/file2"]
	ce.affectedItems, err = ce.matcher.AffectedApps(ctx, ce.fileList, targetBranch, repo)
	if err != nil {
		telemetry.SetError(span, err, "Get Affected Apps")
		ce.logger.Error().Caller().Err(err).Msg("could not get list of affected apps and appsets")
	}
	for _, appSet := range ce.affectedItems.ApplicationSets {
		apps, err := ce.generateAppSetApps(ctx, appSet, generator.PRContext{
			RepoURL: ce.pullRequest.CloneURL,
			HeadSHA: ce.pullRequest.SHA,
		})
		if err != nil {
			ce.logger.Error().Caller().Err(err).Str("appset", appSet.Name).Msg("could not generate apps from appSet")
			ce.appSetSpecFindings = append(ce.appSetSpecFindings, appSetErrorFinding(appSet, err))
			continue
		}

		// Build a set of appset-generated app names for fast lookup.
		generatedNames := make(map[string]struct{}, len(apps))
		for _, a := range apps {
			generatedNames[a.Name] = struct{}{}
		}

		// Apps the AppSet produced at base but no longer produces at head are
		// being removed by this PR. Their source path is gone from the PR tree,
		// so rendering them can only fail on a missing directory.
		removedNames := make(map[string]struct{})

		// Also generate at base (AppSet's configured revision) so we can
		// diff the per-Application spec produced by the AppSet across the
		// PR and surface "added/removed/modified by AppSet" findings. PRs
		// that add a values file for a new Application show up here even
		// when the underlying helm-render diff is identical.
		baseApps, baseErr := ce.generateAppSetApps(ctx, appSet, generator.PRContext{})
		if baseErr != nil {
			ce.logger.Warn().Caller().Err(baseErr).Str("appset", appSet.Name).
				Msg("could not generate base apps from appSet; spec diff will be skipped")
		} else {
			// vcsNote is created later in Process; stash findings and flush
			// once the note exists. Narrow the diff to apps the PR's changed
			// files actually affect — otherwise a PR branch that is far behind
			// the base branch floods the report with "removed by AppSet"
			// findings for unrelated apps (see appSetSpecDiffForChange).
			ce.appSetSpecFindings = append(ce.appSetSpecFindings,
				appSetSpecDiffForChange(ce.logger, appSet.Name, apps, baseApps, ce.fileList, ce.pullRequest.BaseRef, ce.pullRequest.DefaultBranch)...)

			for _, a := range baseApps {
				if _, stillGenerated := generatedNames[a.Name]; !stillGenerated {
					removedNames[a.Name] = struct{}{}
				}
			}
		}

		// Remove matcher-found apps that the appset generator also produced,
		// so the appset-generated version (which reflects PR template changes) wins.
		filtered := ce.affectedItems.Applications[:0]
		for _, existing := range ce.affectedItems.Applications {
			if _, ok := generatedNames[existing.Name]; ok {
				ce.logger.Debug().Caller().Msgf("replacing matcher app %s with appset-generated version", existing.Name)
				continue
			}
			if _, removed := removedNames[existing.Name]; removed {
				ce.logger.Debug().Caller().Msgf("skipping matcher app %s: removed by appset %s", existing.Name, appSet.Name)
				continue
			}
			filtered = append(filtered, existing)
		}

		// Limit the AppSet-generated apps we queue to those whose source
		// paths actually overlap with the PR's changed files. Without this
		// filter, a PR that touches the AppSet's own config (e.g. an
		// argocd-infra-prod values.yaml that hosts the AppSet) would queue
		// every app the AppSet generates (hundreds), since the matcher
		// flagged the AppSet itself as affected. Structural changes to the
		// AppSet still surface via the spec-diff findings collected above.
		queued := filterAppsByChangeList(apps, ce.fileList, ce.pullRequest.BaseRef, ce.pullRequest.DefaultBranch, ce.logger)
		ce.affectedItems.Applications = append(filtered, queued...)
	}

	span.SetAttributes(
		attribute.Int("numAffectedApps", len(ce.affectedItems.Applications)),
		attribute.Int("numAffectedAppSets", len(ce.affectedItems.ApplicationSets)),
		attribute.String("affectedApps", fmt.Sprintf("%+v", ce.affectedItems.Applications)),
		attribute.String("affectedAppSets", fmt.Sprintf("%+v", ce.affectedItems.ApplicationSets)),
	)
	for _, app := range ce.affectedItems.Applications {
		ce.logger.Debug().Caller().Msgf("Affected apps: %+v", app.Name)
	}
	for _, appset := range ce.affectedItems.ApplicationSets {
		ce.logger.Debug().Caller().Msgf("Affected appSets: %+v", appset.Name)
	}

	return err
}

// appSetPanicError is a panic recovered while generating an ApplicationSet's
// applications.
type appSetPanicError struct {
	value any
	stack []byte
}

func (e appSetPanicError) Error() string {
	return fmt.Sprintf("panic: %v", e.value)
}

// generateAppSetApps runs the generator for one ApplicationSet. Generation is
// delegated to Argo CD's library, so a panic in it becomes an error for that
// ApplicationSet rather than ending the whole check.
func (ce *CheckEvent) generateAppSetApps(ctx context.Context, appSet v1alpha1.ApplicationSet, pr generator.PRContext) (apps []v1alpha1.Application, err error) {
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			ce.logger.Error().Caller().Any("error", r).Str("appset", appSet.Name).
				Str("stack", string(stack)).Msg("panic while generating apps from appSet")
			apps, err = nil, appSetPanicError{value: r, stack: stack}
		}
	}()

	return ce.generator.GenerateApplicationSetApps(ctx, appSet, &ce.ctr, pr)
}

// appSetErrorFinding reports an ApplicationSet whose applications could not be
// generated in its own section of the PR comment. An unsupported generator is
// a warning: it is a limit of kubechecks, not a problem with the PR.
func appSetErrorFinding(appSet v1alpha1.ApplicationSet, err error) appSetSpecFinding {
	section := appSet.Name
	if appSet.Namespace != "" {
		section = appSet.Namespace + "/" + section
	}
	f := appSetSpecFinding{
		AppName:    section + " (ApplicationSet)",
		AppSetName: appSet.Name,
		Action:     "could not generate applications from",
		Body:       fmt.Sprintf("```\n%s\n```", err),
		State:      pkg.StateError,
	}

	if panicErr, ok := errors.AsType[appSetPanicError](err); ok {
		f.Action = "panicked generating applications from"
		f.Body = panicDetails("generating applications from this ApplicationSet", panicErr.value, panicErr.stack)
		f.State = pkg.StatePanic
	} else if unsupported, ok := errors.AsType[generator.UnsupportedGeneratorError](err); ok {
		f.Action = fmt.Sprintf("unsupported %s generator in", unsupported.Generator)
		f.Body = fmt.Sprintf("kubechecks cannot evaluate the %s generator, so the applications this ApplicationSet generates were not checked.", unsupported.Generator)
		f.State = pkg.StateWarning
	}
	return f
}

func canonicalize(cloneURL string) (pkg.RepoURL, error) {
	parsed, _, err := pkg.NormalizeRepoUrl(cloneURL)
	if err != nil {
		return pkg.RepoURL{}, fmt.Errorf("failed to parse clone url: %w", err)
	}

	return parsed, nil
}

type repoKey string

func generateRepoKey(cloneURL pkg.RepoURL, branchName string) repoKey {
	key := fmt.Sprintf("%s|||%s", cloneURL.CloneURL(""), branchName)
	return repoKey(key)
}

func (ce *CheckEvent) getRepo(ctx context.Context, cloneURL, branchName string) (*git.Repo, error) {
	var (
		err  error
		repo *git.Repo
	)
	ce.logger.Info().Stack().Caller().Str("branchName", branchName).Msg("cloning repo")
	ce.repoLock.Lock()
	defer ce.repoLock.Unlock()

	parsed, err := canonicalize(cloneURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse clone url: %w", err)
	}
	cloneURL = parsed.CloneURL(ce.ctr.VcsClient.CloneUsername())

	branchName = strings.TrimSpace(branchName)
	if branchName == "" {
		branchName = "HEAD"
	}
	reposKey := generateRepoKey(parsed, branchName)

	if repo, ok := ce.clonedRepos[reposKey]; ok {
		return repo, nil
	}

	repo, err = ce.repoManager.Clone(ctx, cloneURL, branchName)
	if err != nil {
		return nil, fmt.Errorf("failed to clone repo: %w", err)
	}

	ce.clonedRepos[reposKey] = repo
	ce.managedRepos = append(ce.managedRepos, repo)

	// if we cloned 'HEAD', figure out its original branch and store a copy of the repo there
	if branchName == "HEAD" {
		remoteHeadBranchName, err := repo.GetRemoteHead(ctx)
		if err != nil {
			return repo, fmt.Errorf("failed to determine remote head: %w", err)
		}

		repo.BranchName = remoteHeadBranchName
		ce.clonedRepos[generateRepoKey(parsed, remoteHeadBranchName)] = repo
	}

	// if we don't have a 'HEAD' saved for the cloned repo, figure out which branch HEAD points to,
	// and if it's the one we just cloned, store a copy of it as 'HEAD' for usage later
	headKey := generateRepoKey(parsed, "HEAD")
	if _, ok := ce.clonedRepos[headKey]; !ok {
		remoteHeadBranchName, err := repo.GetRemoteHead(ctx)
		if err != nil {
			return repo, fmt.Errorf("failed to determine remote head: %w", err)
		}
		if remoteHeadBranchName == repo.BranchName {
			ce.clonedRepos[headKey] = repo
		}
	}

	return repo, nil
}

func (ce *CheckEvent) Process(ctx context.Context) error {
	defer ce.releaseRepos(context.WithoutCancel(ctx))
	return ce.settle(ctx, ce.process(ctx))
}

// releaseRepos hands back every repo this check got from the repo manager.
func (ce *CheckEvent) releaseRepos(ctx context.Context) {
	ce.repoLock.Lock()
	defer ce.repoLock.Unlock()
	for _, repo := range ce.managedRepos {
		ce.repoManager.Release(ctx, repo)
	}
	ce.managedRepos = nil
}

func (ce *CheckEvent) settle(ctx context.Context, err error) error {
	switch {
	case ce.superseded:
		return nil
	case errors.Is(context.Cause(ctx), pkg.ErrCheckSuperseded):
		ce.logger.Info().Msg("check cancelled, the PR has a newer commit")
		return nil
	case err != nil && errors.Is(context.Cause(ctx), pkg.ErrShuttingDown):
		// The check didn't finish, so its comment and any status it set
		// are incomplete.
		ce.logger.Warn().Msg("check cancelled, kubechecks is shutting down")
		ce.reportShutdown(ctx)
	case ce.finalStatusSet:
	case err != nil:
		ce.finalStatus(ctx, pkg.WorstState(pkg.StateError, ce.unsentStatus))
	case ce.unsentStatus != pkg.StateNone:
		ce.finalStatus(ctx, ce.unsentStatus)
	default:
		ce.finalStatus(ctx, pkg.StateSkip)
	}
	return err
}

const timedOutNote = "⚠️ **This check timed out**, so apps that had not finished are missing or incomplete. " +
	"Comment `%s` to run it again.\n\n"

// stoppedByQueue reports whether the queue cancelled ctx because the PR has a
// newer commit or kubechecks is shutting down. A step that then fails did so
// because of the cancel, and settle reports it; a comment about the failure
// itself would be wrong.
func stoppedByQueue(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, pkg.ErrCheckSuperseded) || errors.Is(cause, pkg.ErrShuttingDown)
}

// shutdownReportTimeout bounds reporting a check cancelled by shutdown. It
// stays well under queue.DefaultCancelGrace, which also covers unwinding.
const shutdownReportTimeout = 4 * time.Second

// reportShutdown sets an error status, then replaces the check's comment (or
// posts one if it has none) and the AI review placeholder with a request to
// re-run it, since the results so far are incomplete. The status goes first so a slow comment update can't
// leave the PR pending.
func (ce *CheckEvent) reportShutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownReportTimeout)
	defer cancel()

	// The status gets at most half the time, so retrying it can't starve the
	// comment.
	statusCtx, cancelStatus := context.WithTimeout(ctx, shutdownReportTimeout/2)
	ce.CommitStatus(statusCtx, pkg.StateError)
	cancelStatus()

	message := fmt.Sprintf("⚠️ Kubechecks restarted while this check was running, so it did not finish.\n\n"+
		"Please re-trigger it by commenting `%s`.", ce.ctr.Config.ReplanCommentMessage)
	message = vcs.WithReportMarker(ce.ctr.Config.Identifier, message)
	var err error
	if ce.vcsNote != nil {
		err = ce.ctr.VcsClient.UpdateMessage(ctx, ce.pullRequest, ce.vcsNote.NoteID, []string{message})
	} else {
		_, err = ce.ctr.VcsClient.PostMessage(ctx, ce.pullRequest, message)
	}
	if err != nil {
		ce.logger.Error().Err(err).Msg("failed to report the interrupted check")
	}
	if ce.aiNote != nil {
		if err := ce.ctr.VcsClient.UpdateMessage(ctx, ce.pullRequest, ce.aiNote.NoteID, []string{message}); err != nil {
			ce.logger.Error().Err(err).Msg("failed to report the interrupted AI review")
		}
	}
}

// finalStatus sets the commit status even when ctx is already cancelled, so a
// check that stops early never leaves its status pending.
func (ce *CheckEvent) finalStatus(ctx context.Context, status pkg.CommitState) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	ce.CommitStatus(ctx, status)
}

// workerCount is the number of app workers a check starts: max-concurrent-checks,
// but at least one so queued apps are always processed.
func (ce *CheckEvent) workerCount() int {
	return max(ce.ctr.Config.MaxConcurrentChecks, 1)
}

func (ce *CheckEvent) process(ctx context.Context) (retErr error) {
	start := time.Now()

	_, span := tracer.Start(ctx, "ProcessCheckEvent")
	defer span.End()

	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			ce.logger.Error().Caller().Any("error", r).Str("stack", string(stack)).Msg("panic while processing check event")
			telemetry.SetError(span, fmt.Errorf("%v", r), "panic while processing check event")
			// A superseded check posts nothing (see settle); otherwise report even if
			// ctx is cancelled, like finalStatus, so the PR is never left pending.
			if !ce.superseded && !errors.Is(context.Cause(ctx), pkg.ErrCheckSuperseded) {
				ce.reportPanic(context.WithoutCancel(ctx), r, stack)
			}
			retErr = fmt.Errorf("panic while processing check event: %v", r)
		}
	}()

	var repo *git.Repo
	var err error

	// Archive mode: Download merge commit archive from VCS
	ce.logger.Info().Msg("using archive mode for PR processing")

	// Set pending first, so the PR shows the check started even if it stops at
	// validation (which then sets an error status).
	ce.CommitStatus(ctx, pkg.StateRunning)

	// Validate PR can be processed in archive mode (check for conflicts)
	if err = ce.ctr.ArchiveManager.ValidatePullRequest(ctx, ce.pullRequest); err != nil {
		if stoppedByQueue(ctx) {
			return fmt.Errorf("failed to validate pull request for archive processing: %w", err)
		}
		ce.logger.Error().Caller().Err(err).Msg("Can not proceed with the download, PR/MR is not ready. (e.g. conflict, draft)")
		if postErr := ce.ctr.ArchiveManager.PostConflictMessage(ctx, ce.pullRequest); postErr != nil {
			ce.logger.Error().Caller().Err(postErr).Msg("failed to post conflict message")
		}
		return fmt.Errorf("failed to validate pull request for archive processing: %w", err)
	}

	// Download and extract archive (contains merged state)
	repo, err = ce.ctr.ArchiveManager.Clone(ctx, ce.pullRequest.CloneURL, ce.pullRequest.BaseRef, ce.pullRequest)
	if err != nil {
		// Note: PostArchiveErrorMessage is also called for pre-download failures
		// (e.g. DownloadArchive timeout, unrecognized URL format). Those fall through
		// to the generic "transient error" message, which is acceptable for the timeout
		// case (user can retry) but misleading for permanent URL parse failures (rare).
		if !stoppedByQueue(ctx) {
			if postErr := ce.ctr.ArchiveManager.PostArchiveErrorMessage(ctx, ce.pullRequest, err); postErr != nil {
				ce.logger.Error().Caller().Err(postErr).Msg("failed to post archive error message")
			}
		}
		return fmt.Errorf("failed to download archive: %w", err)
	}
	defer ce.ctr.ArchiveManager.Release(repo.CloneURL, repo.MergeCommitSHA)

	// Store the archived repo in clonedRepos map so getRepo() can find it
	// This prevents workers from re-cloning with git
	parsed, err := canonicalize(ce.pullRequest.CloneURL)
	if err != nil {
		return fmt.Errorf("failed to canonicalize clone URL: %w", err)
	}
	ce.repoLock.Lock()
	// Store under the HeadRef key (the branch being checked)
	ce.clonedRepos[generateRepoKey(parsed, ce.pullRequest.HeadRef)] = repo
	// Store under BaseRef if different
	if ce.pullRequest.HeadRef != ce.pullRequest.BaseRef {
		ce.clonedRepos[generateRepoKey(parsed, ce.pullRequest.BaseRef)] = repo
	}
	// IMPORTANT: Also store under "HEAD" key because ArgoCD often requests "HEAD"
	// which means "the default branch" (usually same as BaseRef)
	ce.clonedRepos[generateRepoKey(parsed, "HEAD")] = repo
	ce.logger.Debug().
		Caller().
		Str("head_ref", ce.pullRequest.HeadRef).
		Str("base_ref", ce.pullRequest.BaseRef).
		Msg("archived repo stored in clonedRepos under multiple keys (HeadRef, BaseRef, HEAD)")
	ce.repoLock.Unlock()

	// Get changed files from VCS API (replaces git diff)
	ce.fileList, err = ce.ctr.ArchiveManager.GetChangedFiles(ctx, ce.pullRequest)
	if err != nil {
		return fmt.Errorf("failed to get changed files from VCS API: %w", err)
	}
	ce.logger.Info().
		Int("file_count", len(ce.fileList)).
		Str("files", strings.Join(ce.fileList, ", ")).
		Msg("Changed files retrieved from VCS API (archive mode)")

	// Generate a list of affected apps, storing them within the CheckEvent (also returns but discarded here)
	if err = ce.GenerateListOfAffectedApps(ctx, repo, ce.pullRequest.BaseRef, generateMatcher); err != nil {
		return fmt.Errorf("failed to generate a list of affected apps: %w", err)
	}

	if ce.isSuperseded(ctx) {
		return nil
	}

	if err = ce.ctr.VcsClient.TidyOutdatedComments(ctx, ce.pullRequest); err != nil {
		ce.logger.Error().Caller().Err(err).Msg("Failed to tidy outdated comments")
	}

	if len(ce.affectedItems.Applications) <= 0 && len(ce.affectedItems.ApplicationSets) <= 0 {
		ce.logger.Info().Msg("No affected apps or appsets, skipping")
		if ce.silentAboutNoChanges() {
			ce.logger.Info().Msg("announce-no-changes is off, not commenting")
			return nil
		}
		note, err := ce.ctr.VcsClient.PostMessage(ctx, ce.pullRequest, fmt.Sprintf("## Kubechecks %s Report\nNo changes", ce.ctr.Config.Identifier))
		if err != nil {
			return fmt.Errorf("failed to post changes: %w", err)
		}
		if note != nil {
			ce.pullRequest.ReportURL = note.URL
		}
		return nil
	}

	// We make one comment per run, containing output for all the apps
	ce.vcsNote, err = ce.createNote(ctx)
	if err != nil {
		return fmt.Errorf("failed to create note: %w", err)
	}
	// The final commit status links to this comment.
	ce.pullRequest.ReportURL = ce.vcsNote.URL

	// Flush any AppSet spec-diff findings collected during
	// GenerateListOfAffectedApps now that vcsNote exists.
	flushAppSetSpecFindings(ctx, ce.vcsNote, ce.appSetSpecFindings)

	// Create a separate placeholder comment for AI review
	if ce.ctr.Config.EnableAIReview {
		ce.aiNote, err = ce.createAIReviewNote(ctx)
		if err != nil {
			ce.logger.Warn().Caller().Err(err).Msg("failed to create AI review note, AI review will be skipped")
			ce.aiReviewChecker = nil // disable AI review for this run
		}
	}

	for num := range ce.workerCount() {

		w := worker{
			appChannel:      ce.appChannel,
			ctr:             ce.ctr,
			logger:          ce.logger.With().Int("workerID", num).Logger(),
			pullRequest:     ce.pullRequest,
			processors:      ce.processors,
			aiReviewChecker: ce.aiReviewChecker,
			vcsNote:         ce.vcsNote,
			changedFiles:    ce.fileList,

			done:              ce.wg.Done,
			getRepo:           ce.getRepo,
			queueApp:          ce.queueApp,
			removeApp:         ce.removeApp,
			addAIReviewResult: ce.addAIReviewResult,
			claimAIReviewSlot: ce.claimAIReviewSlot,
		}
		go w.run(ctx)
	}
	ce.logger.Info().Msgf("adding %d apps to the queue", len(ce.affectedItems.Applications))
	// Produce apps onto channel
	for _, app := range ce.affectedItems.Applications {
		ce.queueApp(app)
	}

	ce.wg.Wait()

	close(ce.appChannel)

	ce.logger.Debug().
		Caller().
		Int("all apps", len(ce.addedAppsSet)).
		Int32("sent apps", ce.appsSent).
		Msg("completed apps")

	ce.logger.Info().Msg("Finished")

	return ce.publish(ctx, start)
}

// timeoutReportTimeout bounds posting the results of a check that timed out.
// It stays under queue.DefaultCancelGrace: a shutdown can't cancel this
// report, so the pod may exit while it runs.
const timeoutReportTimeout = 6 * time.Second

// headReadTimeout bounds reading the PR head before publishing, and updating
// the comments of a check the PR has moved past.
const (
	headReadTimeout = 2 * time.Second
	headReads       = 2
)

// headReadInterval is the pause before reading a different head again.
var headReadInterval = time.Second

// retirePlaceholders replaces, or deletes, this check's "running" comments once the PR has
// moved on. The newer check hides comments that exist when it starts, which
// may be before these were posted, so they are not left saying the check is
// running. Like a check the queue supersedes, it sets no status: the old
// commit's status no longer matters.
func (ce *CheckEvent) retirePlaceholders(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), headReadTimeout)
	defer cancel()
	message := vcs.WithReportMarker(ce.ctr.Config.Identifier, fmt.Sprintf(
		"This check of commit %s was not finished: the pull request has a newer commit, which is checked separately.", ce.pullRequest.SHA))
	for _, note := range []*msg.Message{ce.vcsNote, ce.aiNote} {
		if note == nil {
			continue
		}
		// with announce-no-changes off the comments just go, unless that fails
		if ce.silentAboutNoChanges() {
			err := ce.ctr.VcsClient.DeleteMessage(ctx, ce.pullRequest, note.NoteID)
			if err == nil {
				continue
			}
			ce.logger.Warn().Err(err).Msg("failed to delete the comment of a superseded check, updating it instead")
		}
		if err := ce.ctr.VcsClient.UpdateMessage(ctx, ce.pullRequest, note.NoteID, []string{message}); err != nil {
			ce.logger.Warn().Err(err).Msg("failed to update the comment of a superseded check")
		}
	}
}

// publish writes the results into the check's comment and the AI review
// comment, and sets the commit status. If the check timed out, it still
// posts what finished, with a note, and the status is at least an error: a
// comment left at "running" would hide the results that did come in.
func (ce *CheckEvent) publish(ctx context.Context, start time.Time) error {
	// A check timed out when its apps didn't finish in time. Aggregating the
	// AI reviews below can still run past the deadline (it then falls back
	// to the raw reviews), which doesn't make the results incomplete.
	timedOut := ctx.Err() != nil && !stoppedByQueue(ctx)
	if stoppedByQueue(ctx) {
		// A newer commit or shutdown: settle reports it, this check posts nothing.
		return fmt.Errorf("check stopped before publishing: %w", context.Cause(ctx))
	}
	// The queue cancels a check only for commits this replica saw: ask the
	// VCS again, since a push may have reached another one meanwhile. A check
	// that timed out skips this: its report has to fit in timeoutReportTimeout.
	if !timedOut {
		if ce.isSuperseded(context.WithoutCancel(ctx)) {
			checksSupersededAtPublish.Inc()
			ce.retirePlaceholders(ctx)
			return nil
		}
	}

	var (
		aiComment   string
		aiState     pkg.CommitState
		suggestions []vcs.ReviewSuggestion
	)
	if ce.aiNote != nil {
		aiComment, aiState, suggestions = ce.buildAIReviewComment(ctx)
	}

	reportCtx, cancel := reportContext(ctx, timedOut)
	defer cancel()
	note := ""
	if timedOut {
		note = fmt.Sprintf(timedOutNote, ce.ctr.Config.ReplanCommentMessage)
	}

	worstStatus := ce.vcsNote.WorstState()
	if ce.aiNote != nil {
		// Factor AI review state into overall commit status
		worstStatus = pkg.WorstState(worstStatus, pkg.BestState(aiState, ce.ctr.Config.WorstAIReviewState))
	}
	if timedOut {
		worstStatus = pkg.WorstState(worstStatus, pkg.StateError)
		// The status goes first, on half the time: the comments can be slow,
		// and nothing sets the status after this if the pod exits meanwhile.
		statusCtx, cancelStatus := context.WithTimeout(reportCtx, timeoutReportTimeout/2)
		ce.CommitStatus(statusCtx, worstStatus)
		cancelStatus()
	}

	// returned once the commit status is set, the checks did run
	postErr := ce.postReport(ctx, reportCtx, start, note)

	aiNoteDeleted := false
	if ce.aiNote != nil && !timedOut && ce.silentAboutNoChanges() && !ce.hasAIReviewResults() {
		// an empty AI review has nothing to say either, its placeholder goes the same way
		ce.logger.Info().Msg("no AI review results and announce-no-changes is off, deleting the AI review comment")
		if err := ce.ctr.VcsClient.DeleteMessage(reportCtx, ce.pullRequest, ce.aiNote.NoteID); err != nil {
			// a placeholder left behind would say the review is still running
			ce.logger.Warn().Caller().Err(err).Msg("failed to delete AI review comment, updating it instead")
		} else {
			aiNoteDeleted = true
		}
	}
	if ce.aiNote != nil && !aiNoteDeleted {
		if note != "" {
			aiComment += "\n\n" + note
		}
		if maxLen := ce.ctr.VcsClient.MaxCommentLength(); len(aiComment) > maxLen {
			ce.logger.Warn().Int("original_length", len(aiComment)).Msg("trimming AI review comment size")
			aiComment = msg.CutAtRune(aiComment, maxLen)
		}
		if err := ce.ctr.VcsClient.UpdateMessage(reportCtx, ce.pullRequest, ce.aiNote.NoteID, []string{aiComment}); err != nil {
			ce.logger.Error().Caller().Err(err).Msg("failed to update AI review comment")
		}
		// Post code suggestions as a separate review with inline comments
		if len(suggestions) > 0 {
			if !ce.ctr.Config.AIReviewPostSuggestions {
				ce.logger.Info().Int("count", len(suggestions)).Msg("AI review inline suggestions suppressed by config (ai-review-post-suggestions=false)")
			} else if err := ce.ctr.VcsClient.PostReviewSuggestions(reportCtx, ce.pullRequest, fmt.Sprintf("## Kubechecks %s AI Suggestion Report ##", ce.ctr.Config.Identifier), suggestions); err != nil {
				ce.logger.Error().Caller().Err(err).Msg("failed to post AI review suggestions")
			}
		}
	}

	if !timedOut {
		ce.CommitStatus(reportCtx, worstStatus)
	}

	if postErr != nil {
		return fmt.Errorf("failed to push comment: %w", postErr)
	}
	if timedOut {
		return fmt.Errorf("check timed out: %w", ctx.Err())
	}
	return nil
}

// silentAboutNoChanges reports whether announce-no-changes is off, so a run
// with nothing to report leaves no comment behind.
func (ce *CheckEvent) silentAboutNoChanges() bool {
	return !ce.ctr.Config.AnnounceNoChanges
}

func (ce *CheckEvent) hasAIReviewResults() bool {
	ce.aiReviewResultsLock.Lock()
	defer ce.aiReviewResultsLock.Unlock()
	return len(ce.aiReviewResults) > 0
}

// postReport writes the results into the check's comment. With
// announce-no-changes off and nothing to report it deletes the placeholder
// instead, unless the check timed out: then the note is the news.
func (ce *CheckEvent) postReport(ctx, reportCtx context.Context, start time.Time, note string) error {
	// A failing check keeps the comment even when no app renders a section,
	// so a failed status always links to something.
	if note == "" && ce.silentAboutNoChanges() && !ce.vcsNote.HasChanges() && ce.vcsNote.WorstState() <= pkg.StateSuccess {
		ce.logger.Info().Msg("nothing to report and announce-no-changes is off, deleting the report comment")
		err := ce.ctr.VcsClient.DeleteMessage(reportCtx, ce.pullRequest, ce.vcsNote.NoteID)
		if err == nil {
			// the status must not link to a comment that is gone
			ce.pullRequest.ReportURL = ""
			return nil
		}
		// a placeholder left behind would say the check is still running
		ce.logger.Warn().Err(err).Msg("could not delete the report comment, posting the report instead")
	}

	chunks := ce.vcsNote.BuildComment(ctx, msg.CommentOptions{
		Start:         start,
		CommitSHA:     ce.pullRequest.SHA,
		LabelFilter:   ce.ctr.Config.LabelFilter,
		ShowDebugInfo: ce.ctr.Config.ShowDebugInfo,
		Identifier:    ce.ctr.Config.Identifier,
		AppsChecked:   len(ce.addedAppsSet),
		TotalChecked:  int(ce.appsSent),
		MaxLength:     ce.ctr.VcsClient.MaxCommentLength(),
		MaxComments:   ce.ctr.Config.MaxCommentsPerCheck,
		Note:          note,
	})

	return ce.ctr.VcsClient.UpdateMessage(reportCtx, ce.pullRequest, ce.vcsNote.NoteID, chunks)
}

// reportContext is what publish posts on. It outlives the check's deadline:
// a check that timed out gets timeoutReportTimeout to report, and one that
// finished in time keeps that long past its deadline, so its posts aren't cut
// off half way. A cancel by the queue (a newer commit, or shutdown) still
// stops it.
func reportContext(ctx context.Context, timedOut bool) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(ctx)
	var (
		reportCtx context.Context
		cancel    context.CancelFunc
	)
	deadline, hasDeadline := ctx.Deadline()
	switch {
	case timedOut:
		reportCtx, cancel = context.WithTimeout(base, timeoutReportTimeout)
	case hasDeadline:
		reportCtx, cancel = context.WithDeadline(base, deadline.Add(timeoutReportTimeout))
	default:
		reportCtx, cancel = context.WithCancel(base)
	}
	if stoppedByQueue(ctx) {
		// AfterFunc would cancel only later, from a goroutine of its own.
		cancel()
	}
	stop := context.AfterFunc(ctx, func() {
		if stoppedByQueue(ctx) {
			cancel()
		}
	})
	return reportCtx, func() {
		stop()
		cancel()
	}
}

func (ce *CheckEvent) removeApp(app v1alpha1.Application) {
	ce.logger.Info().Str("app", app.Name).Msg("removing app")

	ce.vcsNote.RemoveApp(app.Name)
}

func (ce *CheckEvent) queueApp(app v1alpha1.Application) {
	ce.addedAppsSetLock.Lock()
	defer ce.addedAppsSetLock.Unlock()

	name := app.Name
	dir := app.Spec.GetSource().Path

	if old, ok := ce.addedAppsSet[name]; ok {
		if reflect.DeepEqual(old, app) {
			return
		}
	}

	ce.addedAppsSet[name] = app

	logger := ce.logger.With().
		Str("app", name).
		Str("dir", dir).
		Str("cluster-name", app.Spec.Destination.Name).
		Str("cluster-server", app.Spec.Destination.Server).
		Logger()
	logger.Info().Msg("adding app for processing")

	ce.wg.Add(1)
	atomic.AddInt32(&ce.appsSent, 1)

	logger.Debug().Caller().Msg("producing app on channel")
	ce.appChannel <- &app
	logger.Debug().Caller().Msg("finished producing app")
}

// isSuperseded reports whether the PR has moved past the commit this check is
// for. Posting then would hide the newer check's comment behind a stale one.
func (ce *CheckEvent) isSuperseded(ctx context.Context) bool {
	// A read can lag a push, so a different head is read again before the
	// results are dropped: the check's own commit may be the head after all.
	var headSHA string
	for i := range headReads {
		if i > 0 {
			time.Sleep(headReadInterval)
		}
		headSHA = ce.readHead(ctx)
		if headSHA == "" || headSHA == ce.pullRequest.SHA {
			return false
		}
	}
	ce.logger.Info().
		Str("check_sha", ce.pullRequest.SHA).
		Str("head_sha", headSHA).
		Msg("PR has a newer commit, skipping this check's results")
	ce.superseded = true
	return true
}

// readHead returns the PR head, or "" when it can't be read.
func (ce *CheckEvent) readHead(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, headReadTimeout)
	defer cancel()
	headSHA, err := ce.ctr.VcsClient.GetPullRequestHeadSHA(ctx, ce.pullRequest)
	if err != nil {
		ce.logger.Warn().Err(err).Msg("could not read the PR head, posting results anyway")
		return ""
	}
	return headSHA
}

// CommitStatus sets the commit status on the MR
// To set the PR/MR status
func (ce *CheckEvent) CommitStatus(ctx context.Context, status pkg.CommitState) {
	_, span := tracer.Start(ctx, "CommitStatus")
	defer span.End()

	if err := ce.ctr.VcsClient.CommitStatus(ctx, ce.pullRequest, status); err != nil {
		log.Warn().Err(err).Msg("failed to update commit status")
		if status != pkg.StateRunning {
			ce.unsentStatus = status
		}
		return
	}
	// Only a status that was actually set counts: otherwise settle would
	// skip its retry and leave the PR pending.
	if status != pkg.StateRunning {
		ce.finalStatusSet = true
		ce.unsentStatus = pkg.StateNone
	}
}

const (
	errorCommentFormat = `
:warning:  **Error while %s** :warning:
` + "```" + `
%v
` + "```" + `

Check kubechecks application logs for more information.
`
)

// createNote creates a generic Note struct that we can write into across all worker threads
func (ce *CheckEvent) createNote(ctx context.Context) (*msg.Message, error) {
	ctx, span := otel.Tracer("check").Start(ctx, "createNote")
	defer span.End()

	ce.logger.Info().Msgf("Creating note")

	return ce.ctr.VcsClient.PostMessage(ctx, ce.pullRequest, fmt.Sprintf("## Kubechecks %s Report\n:hourglass: kubechecks running...", ce.ctr.Config.Identifier))
}

// createAIReviewNote creates the initial placeholder comment for the AI review.
func (ce *CheckEvent) createAIReviewNote(ctx context.Context) (*msg.Message, error) {
	ctx, span := otel.Tracer("check").Start(ctx, "createAIReviewNote")
	defer span.End()

	ce.logger.Info().Msg("Creating AI review note")

	return ce.ctr.VcsClient.PostMessage(ctx, ce.pullRequest, fmt.Sprintf("## Kubechecks %s Report — AI Review\n:hourglass: AI review running...", ce.ctr.Config.Identifier))
}

// effectiveAIReviewMax returns the effective AI review cap, clamped to the hard limit.
func (ce *CheckEvent) effectiveAIReviewMax() int {
	maxApps := ce.ctr.Config.AIReviewMaxApps
	if maxApps <= 0 {
		maxApps = AIReviewHardMaxApps
	}
	if maxApps > AIReviewHardMaxApps {
		maxApps = AIReviewHardMaxApps
	}
	return maxApps
}

// claimAIReviewSlot atomically claims an AI review slot. Returns true if under the cap.
func (ce *CheckEvent) claimAIReviewSlot() bool {
	n := int(ce.aiReviewCount.Add(1))
	if n > ce.effectiveAIReviewMax() {
		ce.aiReviewSkipped.Add(1)
		return false
	}
	return true
}

// addAIReviewResult collects an AI review result (thread-safe).
func (ce *CheckEvent) addAIReviewResult(appName string, result msg.Result, suggestions []vcs.ReviewSuggestion) {
	ce.aiReviewResultsLock.Lock()
	defer ce.aiReviewResultsLock.Unlock()
	ce.aiReviewResults = append(ce.aiReviewResults, aiReviewAppResult{AppName: appName, Result: result, Suggestions: suggestions})
}

// buildAIReviewComment aggregates all AI review results into a single comment and collects suggestions.
// When multiple apps are reviewed, runs the aggregator LLM to consolidate duplicate findings.
func (ce *CheckEvent) buildAIReviewComment(ctx context.Context) (string, pkg.CommitState, []vcs.ReviewSuggestion) {
	ce.aiReviewResultsLock.Lock()
	defer ce.aiReviewResultsLock.Unlock()

	header := fmt.Sprintf("## Kubechecks %s Report — AI Review\n\n", ce.ctr.Config.Identifier)

	if len(ce.aiReviewResults) == 0 {
		return fmt.Sprintf("## Kubechecks %s Report — AI Review\nNo review results.", ce.ctr.Config.Identifier), pkg.StateNone, nil
	}

	// Collect worst state and deduplicated suggestions
	worstState := pkg.StateNone
	var allSuggestions []vcs.ReviewSuggestion
	seen := make(map[string]bool)
	appReviews := make(map[string]string)
	for _, r := range ce.aiReviewResults {
		appReviews[r.AppName] = r.Result.Details
		worstState = pkg.WorstState(worstState, r.Result.State)
		for _, s := range r.Suggestions {
			key := fmt.Sprintf("%s:%d:%d:%s", s.Path, s.StartLine, s.EndLine, s.Suggestion)
			if seen[key] {
				continue
			}
			seen[key] = true
			allSuggestions = append(allSuggestions, s)
		}
	}

	// If multiple apps, run aggregator to consolidate findings
	var reviewBody string
	if len(appReviews) > 1 && ce.ctr.Config.EnableAIReview && ce.aiReviewChecker != nil {
		consolidated, err := ce.aiReviewChecker.AggregateReviews(ctx, appReviews)
		if err != nil {
			ce.logger.Warn().Caller().Err(err).Msg("aggregation failed, using raw reviews")
			reviewBody = buildRawReviewBody(appReviews)
		} else {
			reviewBody = consolidated
		}
	} else {
		reviewBody = buildRawReviewBody(appReviews)
	}

	// Append cap notice if any apps were skipped
	skipped := int(ce.aiReviewSkipped.Load())
	if skipped > 0 {
		totalApps := len(ce.affectedItems.Applications)
		reviewed := len(ce.aiReviewResults)
		effectiveMax := ce.effectiveAIReviewMax()
		capType := "configured limit"
		if effectiveMax == AIReviewHardMaxApps && ce.ctr.Config.AIReviewMaxApps > AIReviewHardMaxApps {
			capType = "hard limit"
		}
		reviewBody += fmt.Sprintf(
			"\n---\n:warning: **AI review cap reached** — reviewed %d of %d affected apps (%s: %d). %d apps were skipped.\n",
			reviewed, totalApps, capType, effectiveMax, skipped,
		)
	}

	return header + reviewBody, worstState, allSuggestions
}

// buildRawReviewBody concatenates per-app reviews without aggregation, wrapped in <details> tags.
// App names are sorted for stable output across runs.
func buildRawReviewBody(appReviews map[string]string) string {
	names := make([]string, 0, len(appReviews))
	for name := range appReviews {
		names = append(names, name)
	}
	sort.Strings(names)

	var sb strings.Builder
	for _, appName := range names {
		fmt.Fprintf(&sb, "<details>\n<summary><code>%s</code></summary>\n\n%s\n\n</details>\n\n", appName, appReviews[appName])
	}
	return sb.String()
}
