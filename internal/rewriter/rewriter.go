// Package rewriter orchestrates the history-rewrite phase of the
// migration: large-file analysis & strip, user-supplied callback scripts,
// and arbitrary filter-repo passthrough flags. It is the only package that
// composes filterrepo + largefiles + workdir into a single Run() pipeline.
//
// rewriter is library-only — it registers no cobra commands. cmd/rewrite.go
// is the thin CLI shim that wires Config from flags/env and calls Run.
package rewriter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mona-actions/gh-commit-remap/pkg/archive"

	"github.com/mona-actions/gh-history-rewrite-migration/internal/atomicfs"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/filterrepo"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/largefiles"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/output"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/workdir"
)

const defaultLargeFileThreshold = 400 * 1024 * 1024

// Input is the v2, mode-unaware rewrite contract. The rewriter derives all
// artifact locations from WorkDir instead of accepting mode-specific paths.
type Input struct {
	WorkDir         *workdir.WorkDir
	LargeFileThresh int64
	UserCallbacks   []string

	// Existing user-facing flags preserved from the v1 config.
	StripLargeFiles bool
	// Analyze selects the path-based filter-repo --analyze flow; without
	// StripLargeFiles it is report-only.
	Analyze           bool
	FilterRepoScripts []string
	FilterRepoFlags   []string
	PreRewriteScripts []string
	// ExcludeRefPatterns selects main-repo refs to remove before scanning history.
	ExcludeRefPatterns []string
	SkipConfirm        bool
	NonInteractive     bool
}

// Config holds user-supplied configuration for a rewrite run.
type Config struct {
	// StripLargeFiles enables the large-file strip. By default it strips
	// blobs by size; with Analyze it uses the analyze→cleanup.txt path flow.
	StripLargeFiles bool
	// Analyze selects the path-based filter-repo --analyze flow; without
	// StripLargeFiles it is report-only.
	Analyze bool
	// LargeFileThreshold is the resolved byte threshold used by the
	// Analyzer. The caller is responsible for parsing user-supplied
	// strings via largefiles.ParseThreshold before constructing the
	// analyzer; rewriter does not re-parse.
	LargeFileThreshold int64
	// FilterRepoScripts is a list of paths to user-supplied callback
	// scripts. Their kind is dispatched via filename suffix (see
	// filterrepo.CallbackKindFor). Duplicate kinds are rejected.
	FilterRepoScripts []string
	// FilterRepoFlags is a list of raw filter-repo argv tokens to pass
	// through. They are validated against filterrepo.ValidateUserFlags.
	FilterRepoFlags []string
	// PreRewriteScripts are user-supplied executables that filter the raw
	// `git fast-export` stream before filter-repo parses it; non-empty means
	// the rewrite uses the stdin pipeline form.
	PreRewriteScripts  []string
	ExcludeRefPatterns []string
	// SkipConfirm bypasses the Gate-1 confirmation prompt before strip.
	SkipConfirm bool
	// NonInteractive turns any would-be prompt into a hard error so
	// scripted runs surface gating issues instead of hanging.
	NonInteractive bool
}

// Result is the structured outcome of a successful Run, suitable for
// rendering as a summary table.
type Result struct {
	StripPerformed bool
	// StripMode is StripNone when no strip was requested. It is set whenever
	// a strip was requested, even if nothing exceeded the threshold.
	StripMode     filterrepo.StripMode
	PathsStripped []string
	// BlobsStripped is an upper bound in size mode: the scan includes
	// unreachable blobs that filter-repo would drop anyway.
	BlobsStripped    int
	LargestStripped  int64
	BytesFreed       int64
	ScriptsRun       []string
	PreScriptsRun    []string
	UserFlagsApplied []string
	CommitsRemapped  int
	Warnings         []string

	// AnalyzeOnly marks a report-only --analyze run: nothing was rewritten and
	// no git archive or commit-map was written, so callers must not remap or import.
	AnalyzeOnly   bool
	AnalyzedPaths int
}

// runnerIface is the minimal subset of *filterrepo.Runner the rewriter
// uses. Defining it locally lets tests inject a stub without touching
// filterrepo internals. All mutating filter-repo work goes through a
// single Run call so exactly one commit-map is produced.
type runnerIface interface {
	Run(ctx context.Context, bareRepoPath string, opts filterrepo.CombinedOpts) error
}

// analyzerIface is the minimal subset of *largefiles.Analyzer the
// rewriter uses.
type analyzerIface interface {
	Analyze(ctx context.Context, bareRepoPath, reportDir string) (*largefiles.Report, error)
	ScanBlobs(ctx context.Context, bareRepoPath string) (*largefiles.BlobReport, error)
}

// confirmFn matches output.Confirm so tests can stub the Gate-1 prompt.
type confirmFn func(prompt string, defaultYes bool) (bool, error)

// Rewriter orchestrates a single rewrite run.
type Rewriter struct {
	wd       *workdir.WorkDir
	runner   runnerIface
	analyzer analyzerIface
	log      output.Logger
	cfg      Config

	// Injectable for tests.
	confirm confirmFn
	isTTY   func() bool
	refGit  refGitFn
}

// New constructs a Rewriter wired to production filterrepo / largefiles
// implementations. The logger may be nil.
func New(wd *workdir.WorkDir, runner *filterrepo.Runner, analyzer *largefiles.Analyzer, log output.Logger, cfg Config) *Rewriter {
	return newWithDeps(wd, runner, analyzer, log, cfg)
}

// newWithDeps is the shared constructor. Tests pass interface stubs;
// New() passes the concrete production types (which implement the
// interfaces directly).
func newWithDeps(wd *workdir.WorkDir, runner runnerIface, analyzer analyzerIface, log output.Logger, cfg Config) *Rewriter {
	return &Rewriter{
		wd:       wd,
		runner:   runner,
		analyzer: analyzer,
		log:      log,
		cfg:      cfg,
		confirm:  output.Confirm,
		isTTY:    output.IsTerminal,
		refGit:   runRefGit,
	}
}

func (r *Rewriter) info(msg string) {
	if r.log != nil {
		r.log.Info(msg)
		return
	}
	output.Info(msg)
}

func (r *Rewriter) warn(msg string) {
	if r.log != nil {
		r.log.Warn(msg)
		return
	}
	output.Warn(msg)
}

// Run executes the v2 mode-unaware rewrite pipeline. New callers pass an
// Input explicitly; legacy callers constructed with New may omit it, in which
// case the constructor WorkDir/Config are used. A Result with AnalyzeOnly set
// means no final git archive or commit-map exists; callers must not remap or import.
func (r *Rewriter) Run(ctx context.Context, inputs ...Input) (*Result, error) {
	in, err := r.resolveInput(inputs)
	if err != nil {
		return nil, err
	}
	patterns, err := ValidateRefExclusions(ctx, in.ExcludeRefPatterns, in.Analyze, in.StripLargeFiles)
	if err != nil {
		return nil, err
	}
	r.wd = in.WorkDir
	r.cfg = Config{
		StripLargeFiles:    in.StripLargeFiles,
		Analyze:            in.Analyze,
		LargeFileThreshold: in.LargeFileThresh,
		FilterRepoScripts:  append([]string(nil), in.FilterRepoScripts...),
		FilterRepoFlags:    append([]string(nil), in.FilterRepoFlags...),
		PreRewriteScripts:  append([]string(nil), in.PreRewriteScripts...),
		ExcludeRefPatterns: patterns,
		SkipConfirm:        in.SkipConfirm,
		NonInteractive:     in.NonInteractive,
	}

	if r.cfg.Analyze && !r.cfg.StripLargeFiles {
		// This runs before the final-archive check because a report changes nothing,
		// so it is safe to repeat after a finished rewrite.
		return r.runAnalyzeOnly(ctx)
	}

	extractDir := in.WorkDir.GitExtractedDir()
	finalArchive := in.WorkDir.GitArchive()

	recordedPatterns, hasRefState, err := r.readRefExclusions()
	if err != nil {
		return nil, err
	}
	if len(patterns) > 0 {
		r.warn(excludedMetadataWarning)
	}
	if atomicfs.IsFileComplete(finalArchive) {
		if !slices.Equal(recordedPatterns, patterns) {
			return nil, errors.New("--exclude-ref-pattern differs from the completed git archive; use a fresh work directory")
		}
		r.info("rewritten git archive already exists; skipping")
		result := r.cachedResult()
		if len(patterns) > 0 {
			result.Warnings = append(result.Warnings, excludedMetadataWarning)
		}
		return result, nil
	}

	refAttempt := len(patterns) > 0 || hasRefState
	if refAttempt {
		if err := r.preserveRefInputs(hasRefState); err != nil {
			return nil, err
		}
		if err := removeRewriteArtifact(r.wd.CommitMap()); err != nil {
			return nil, err
		}
	}
	if hasRefState {
		if err := atomicfs.RemoveDirComplete(extractDir); err != nil {
			return nil, err
		}
	}

	repos, err := r.extractRepos()
	if err != nil {
		return nil, err
	}
	bareCommitMap := filepath.Join(repos.Main, "filter-repo", "commit-map")

	mode := r.cfg.stripMode()
	if len(r.cfg.FilterRepoFlags) > 0 {
		if err := filterrepo.ValidateUserFlags(r.cfg.FilterRepoFlags, mode); err != nil {
			return nil, err
		}
	}
	if err := r.validateScripts(); err != nil {
		return nil, err
	}
	if refAttempt {
		if err := atomicfs.RemoveDirComplete(extractDir); err != nil {
			return nil, err
		}
		if err := r.writeRefExclusions(); err != nil {
			return nil, fmt.Errorf("write ref exclusion state: %w", err)
		}
	}
	if err := r.excludeRefs(ctx, repos.Main); err != nil {
		return nil, err
	}

	result := &Result{}
	if len(patterns) > 0 {
		result.Warnings = append(result.Warnings, excludedMetadataWarning)
	}
	r.addWikiWarning(repos, result)

	var pathsFromFile string
	var stripBiggerThan int64
	result.StripMode = mode
	switch mode {
	case filterrepo.StripByPath:
		pathsFromFile, err = r.prepareStrip(ctx, repos.Main, result)
	case filterrepo.StripBySize:
		stripBiggerThan, err = r.prepareSizeStrip(ctx, repos.Main, result)
	}
	if err != nil {
		return nil, err
	}

	stripRequested := pathsFromFile != "" || stripBiggerThan > 0
	rewriteRan := stripRequested || len(r.cfg.FilterRepoScripts) > 0 || len(r.cfg.FilterRepoFlags) > 0 || len(r.cfg.PreRewriteScripts) > 0
	if rewriteRan {
		opts := filterrepo.CombinedOpts{
			StripMode:            mode,
			PathsFromFile:        pathsFromFile,
			StripBlobsBiggerThan: stripBiggerThan,
			ScriptPaths:          r.cfg.FilterRepoScripts,
			PassthroughFlags:     r.cfg.FilterRepoFlags,
			PreRewriteScripts:    r.cfg.PreRewriteScripts,
		}
		if err := r.runner.Run(ctx, repos.Main, opts); err != nil {
			// A failed rewrite can leave the bare repo half-mutated; drop its
			// completion sentinel so a resume re-extracts from the raw archive.
			atomicfs.InvalidateDirComplete(extractDir)
			return nil, fmt.Errorf("filter-repo rewrite: %w", err)
		}
		result.StripPerformed = stripRequested
		for _, p := range r.cfg.FilterRepoScripts {
			result.ScriptsRun = append(result.ScriptsRun, filepath.Base(p))
		}
		for _, p := range r.cfg.PreRewriteScripts {
			result.PreScriptsRun = append(result.PreScriptsRun, filepath.Base(p))
		}
		if len(r.cfg.FilterRepoFlags) > 0 {
			result.UserFlagsApplied = sanitizeUserFlags(r.cfg.FilterRepoFlags)
		}

		w := "git filter-repo strips GPG signatures; rewritten commits will be unsigned."
		result.Warnings = append(result.Warnings, w)
		r.warn(w)
	}

	if w := r.lfsWarning(repos.Main); w != "" {
		result.Warnings = append(result.Warnings, w)
		r.warn(w)
	}

	// Hand off the commit-map whenever filter-repo produced one — or the
	// source already carries one (e.g. an empty map for a no-rewrite repo)
	// — so the downstream remap can run. A pure no-op with no source map
	// produces none, and we stay silent rather than warn misleadingly.
	srcInfo, srcErr := os.Stat(bareCommitMap)
	srcCommitMap := srcErr == nil && !srcInfo.IsDir()
	if srcCommitMap || rewriteRan {
		if w := r.handoffCommitMap(bareCommitMap); w != "" {
			result.Warnings = append(result.Warnings, w)
			r.warn(w)
		}
		if r.wd.HasCommitMap() {
			if n, err := filterrepo.CountCommitsRemapped(r.wd.CommitMap()); err == nil {
				result.CommitsRemapped = n
			}
		}
	}

	if len(patterns) > 0 {
		_, remaining, err := r.excludedRefs(ctx, repos.Main)
		if err != nil {
			return nil, err
		}
		if len(remaining) > 0 {
			return nil, fmt.Errorf("rewrite recreated excluded ref %s; refusing to archive", remaining[0].name)
		}
	}
	if err := atomicfs.WriteFileAtomicPath(finalArchive, func(partialPath string) error {
		return archive.ReTarDir(extractDir, partialPath)
	}); err != nil {
		return nil, fmt.Errorf("write rewritten git archive: %w", err)
	}

	return result, nil
}

// runAnalyzeOnly runs filter-repo --analyze and reports flagged paths without
// rewriting, writing the final archive, or handing off a commit-map.
func (r *Rewriter) runAnalyzeOnly(ctx context.Context) (*Result, error) {
	if len(r.cfg.FilterRepoScripts) > 0 || len(r.cfg.FilterRepoFlags) > 0 || len(r.cfg.PreRewriteScripts) > 0 {
		return nil, errors.New("--analyze without --strip-large-files is report-only; remove --filter-repo-script/--filter-repo-flag/--pre-rewrite-script or add --strip-large-files")
	}
	repos, err := r.extractRepos()
	if err != nil {
		return nil, err
	}
	result := &Result{AnalyzeOnly: true}
	r.addWikiWarning(repos, result)

	report, err := r.analyzer.Analyze(ctx, repos.Main, r.wd.AnalysisDir())
	if err != nil {
		return nil, fmt.Errorf("analyze large files: %w", err)
	}
	if len(report.Flagged) == 0 {
		r.info("no files exceed threshold")
	} else {
		r.printFlaggedTable(report)
	}
	r.info(fmt.Sprintf("analysis report written to %s; no changes made", r.wd.AnalysisDir()))
	result.AnalyzedPaths = len(report.Flagged)
	return result, nil
}

// extractRepos untars the raw git archive (unless a complete extraction is
// already present) and locates the bare repos inside it.
func (r *Rewriter) extractRepos() (workdir.RepoPaths, error) {
	rawGit := r.wd.RawGitArchive()
	extractDir := r.wd.GitExtractedDir()
	if !atomicfs.IsDirComplete(extractDir) {
		if err := os.RemoveAll(extractDir); err != nil {
			return workdir.RepoPaths{}, fmt.Errorf("prepare git extraction dir: %w", err)
		}
		if _, err := archive.UnTar(rawGit, extractDir); err != nil {
			return workdir.RepoPaths{}, fmt.Errorf("extract raw git archive %s: %w", rawGit, err)
		}
		if err := atomicfs.MarkDirComplete(extractDir); err != nil {
			return workdir.RepoPaths{}, fmt.Errorf("mark git extraction complete: %w", err)
		}
	}
	repos, err := workdir.FindBareRepo(extractDir)
	if err != nil {
		return workdir.RepoPaths{}, wrapFindBareRepoError(extractDir, err)
	}
	return repos, nil
}

func (r *Rewriter) addWikiWarning(repos workdir.RepoPaths, result *Result) {
	if repos.Wiki == "" {
		return
	}
	w := fmt.Sprintf("companion wiki %s included unmodified; history rewrite and large-file strip were not applied to it", repos.Wiki)
	result.Warnings = append(result.Warnings, w)
	r.warn(w)
}

func (r *Rewriter) resolveInput(inputs []Input) (Input, error) {
	if len(inputs) > 1 {
		return Input{}, errors.New("rewriter: Run accepts at most one Input")
	}
	if len(inputs) == 1 {
		in := inputs[0]
		if in.WorkDir == nil {
			return Input{}, errors.New("rewriter: WorkDir is nil")
		}
		if in.LargeFileThresh <= 0 {
			in.LargeFileThresh = defaultLargeFileThreshold
		}
		if len(in.UserCallbacks) > 0 {
			in.FilterRepoFlags = append(callbackFlags(in.UserCallbacks), in.FilterRepoFlags...)
		}
		return in, nil
	}
	if r.wd == nil {
		return Input{}, errors.New("rewriter: WorkDir is nil")
	}
	threshold := r.cfg.LargeFileThreshold
	if threshold <= 0 {
		threshold = defaultLargeFileThreshold
	}
	return Input{
		WorkDir:            r.wd,
		LargeFileThresh:    threshold,
		StripLargeFiles:    r.cfg.StripLargeFiles,
		Analyze:            r.cfg.Analyze,
		FilterRepoScripts:  append([]string(nil), r.cfg.FilterRepoScripts...),
		FilterRepoFlags:    append([]string(nil), r.cfg.FilterRepoFlags...),
		PreRewriteScripts:  append([]string(nil), r.cfg.PreRewriteScripts...),
		ExcludeRefPatterns: append([]string(nil), r.cfg.ExcludeRefPatterns...),
		SkipConfirm:        r.cfg.SkipConfirm,
		NonInteractive:     r.cfg.NonInteractive,
	}, nil
}

func callbackFlags(callbacks []string) []string {
	flags := make([]string, 0, len(callbacks))
	for _, cb := range callbacks {
		flags = append(flags, "--commit-callback="+cb)
	}
	return flags
}

func (r *Rewriter) cachedResult() *Result {
	res := &Result{}
	if r.wd != nil && r.wd.HasCommitMap() {
		if n, err := filterrepo.CountCommitsRemapped(r.wd.CommitMap()); err == nil {
			res.CommitsRemapped = n
		}
	}
	return res
}

func wrapFindBareRepoError(root string, err error) error {
	switch {
	case errors.Is(err, workdir.ErrMultipleBareRepos):
		return fmt.Errorf("multi-repo migrations are not supported: extracted git archive contains multiple .git directories under %s; please migrate one repo at a time: %w", root, err)
	// Must precede ErrNoBareRepo: ErrWikiOnly wraps it, so errors.Is matches both.
	case errors.Is(err, workdir.ErrWikiOnly):
		return fmt.Errorf("only a wiki repository found under %s; the archive must include the main repository: %w", root, err)
	case errors.Is(err, workdir.ErrNoBareRepo):
		return fmt.Errorf("no .git directory found under %s; archive may be corrupt or empty: %w", root, err)
	default:
		return err
	}
}

// stripMode maps --strip-large-files [--analyze] to a filterrepo.StripMode.
func (c Config) stripMode() filterrepo.StripMode {
	switch {
	case !c.StripLargeFiles:
		return filterrepo.StripNone
	case c.Analyze:
		return filterrepo.StripByPath
	default:
		return filterrepo.StripBySize
	}
}

// prepareStrip analyzes large files, writes cleanup.txt, prints the table, and
// runs Gate-1 confirmation. It does NOT run filter-repo (the strip is folded
// into Run); StripPerformed is set by the caller after the rewrite succeeds.
// Returns the cleanup.txt path to feed Run, or "" when nothing is flagged.
func (r *Rewriter) prepareStrip(ctx context.Context, bareRepoPath string, result *Result) (string, error) {
	report, err := r.analyzer.Analyze(ctx, bareRepoPath, r.wd.AnalysisDir())
	if err != nil {
		return "", fmt.Errorf("analyze large files: %w", err)
	}
	if len(report.Flagged) == 0 {
		r.info("no files exceed threshold; nothing to strip")
		return "", nil
	}
	if err := report.WriteCleanupFile(r.wd.CleanupTxt()); err != nil {
		return "", fmt.Errorf("write cleanup.txt: %w", err)
	}
	r.printFlaggedTable(report)

	prompt := fmt.Sprintf("Strip these %d paths from history? This rewrites all commits.", len(report.Flagged))
	if err := r.gate1(prompt); err != nil {
		return "", err
	}

	for _, f := range report.Flagged {
		result.PathsStripped = append(result.PathsStripped, f.Path)
		fp := f.Footprint()
		result.BytesFreed += fp
		if fp > result.LargestStripped {
			result.LargestStripped = fp
		}
	}
	return r.wd.CleanupTxt(), nil
}

// prepareSizeStrip scans blob sizes (cheap, no filter-repo --analyze), writes
// large-blobs.txt, prints a summary, and runs Gate 1. It returns the byte
// threshold for --strip-blobs-bigger-than, or 0 when no strip is needed.
func (r *Rewriter) prepareSizeStrip(ctx context.Context, bareRepoPath string, result *Result) (int64, error) {
	report, err := r.analyzer.ScanBlobs(ctx, bareRepoPath)
	if err != nil {
		return 0, fmt.Errorf("scan blob sizes: %w", err)
	}
	threshold := report.Threshold
	// filter-repo checks blob sizes after pre-rewrite scripts run, so a script
	// can push a blob over the threshold that the scan never saw.
	preScripts := len(r.cfg.PreRewriteScripts) > 0
	if preScripts {
		w := "blob counts come from the scan before pre-rewrite scripts ran; blobs the scripts pushed over the threshold are stripped but not counted."
		result.Warnings = append(result.Warnings, w)
		r.warn(w)
	}
	if len(report.Blobs) == 0 {
		// Delete a list from an earlier run so it doesn't suggest blobs are about to be stripped.
		if err := os.Remove(r.wd.LargeBlobsTxt()); err != nil && !os.IsNotExist(err) {
			return 0, fmt.Errorf("remove stale large blob list: %w", err)
		}
		if !preScripts {
			r.info("no blobs exceed threshold; nothing to strip")
			return 0, nil
		}
		prompt := fmt.Sprintf("No blobs exceed %s before pre-rewrite scripts run. Strip any the scripts produce above it? This rewrites all commits.", output.HumanBytes(threshold))
		if err := r.gate1(prompt); err != nil {
			return 0, err
		}
		return threshold, nil
	}
	if err := report.WriteBlobList(r.wd.LargeBlobsTxt()); err != nil {
		return 0, fmt.Errorf("write large blob list: %w", err)
	}
	output.Table([]string{"metric", "value"}, [][]string{
		{"threshold", output.HumanBytes(threshold)},
		{"blobs over threshold", fmt.Sprintf("%d of %d", len(report.Blobs), report.TotalBlobs)},
		{"largest blob", output.HumanBytes(report.Largest)},
		{"total size", output.HumanBytes(report.Total)},
	})
	r.info(fmt.Sprintf("blob list written to %s", r.wd.LargeBlobsTxt()))

	prompt := fmt.Sprintf("Strip up to %d blobs larger than %s from history? This rewrites all commits.", len(report.Blobs), output.HumanBytes(threshold))
	if preScripts {
		prompt = fmt.Sprintf("Strip up to %d blobs larger than %s from history, plus any the pre-rewrite scripts produce? This rewrites all commits.", len(report.Blobs), output.HumanBytes(threshold))
	}
	if err := r.gate1(prompt); err != nil {
		return 0, err
	}

	result.BlobsStripped = len(report.Blobs)
	result.LargestStripped = report.Largest
	result.BytesFreed = report.Total
	return threshold, nil
}

// gate1 confirms a history-rewriting strip. Without --yes it refuses to run
// unattended rather than block on a prompt nobody can answer.
func (r *Rewriter) gate1(prompt string) error {
	if r.cfg.SkipConfirm {
		return nil
	}
	if r.cfg.NonInteractive {
		return errors.New("--yes required to strip files when --non-interactive is set")
	}
	if !r.isTTY() {
		return errors.New("--yes required to strip files when not running on a TTY")
	}
	ok, err := r.confirm(prompt, false)
	if err != nil {
		return fmt.Errorf("confirmation prompt failed: %w", err)
	}
	if !ok {
		return errors.New("rewrite aborted by user")
	}
	return nil
}

// checks flags for scripts and duplicate flags before any rewrite work
func (r *Rewriter) validateScripts() error {
	seen := map[string]string{}
	for name := range filterrepo.PassthroughCallbackKinds(r.cfg.FilterRepoFlags) {
		seen[name] = "--filter-repo-flag " + name
	}
	for _, p := range r.cfg.FilterRepoScripts {
		kind, err := filterrepo.CallbackKindFor(p)
		if err != nil {
			return err
		}
		if other, dup := seen[kind]; dup {
			return fmt.Errorf("duplicate %s callback: %s and %s", kind, other, p)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("callback script %s: %w", p, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("callback script %s: not a regular file", p)
		}
		seen[kind] = p
	}

	// Validate pre-rewrite scripts and flags up front, so misconfiguration
	// fails before the Gate-1 prompt and before any history is touched.
	if len(r.cfg.PreRewriteScripts) > 0 {
		if _, err := filterrepo.ValidatePreRewriteScripts(r.cfg.PreRewriteScripts); err != nil {
			return err
		}
		if err := filterrepo.ValidatePreRewriteFlags(r.cfg.FilterRepoFlags); err != nil {
			return err
		}
	}
	return nil
}

func (r *Rewriter) printFlaggedTable(report *largefiles.Report) {
	headers := []string{"path", "max-blob", "cumulative", "reason"}
	rows := make([][]string, 0, len(report.Flagged))
	for _, f := range report.Flagged {
		rows = append(rows, []string{
			f.Path,
			output.HumanBytes(f.MaxDeletedUnpackedBytes),
			output.HumanBytes(f.CumulativeBytes),
			f.Reason,
		})
	}
	output.Table(headers, rows)
}

// lfsWarning returns a non-empty message when probable LFS objects are
// detected near the bare repo. filter-repo does not rewrite LFS pointer
// mappings; the operator must handle LFS separately.
func (r *Rewriter) lfsWarning(bareRepoPath string) string {
	extractRoot := r.wd.GitExtractedDir()
	candidates := []string{
		filepath.Join(bareRepoPath, "lfs", "objects"),
		filepath.Join(extractRoot, "git-lfs"),
	}
	for _, p := range candidates {
		info, err := os.Stat(p)
		if err == nil && info.IsDir() {
			return fmt.Sprintf("LFS objects detected at %s — git filter-repo does not rewrite LFS pointer mappings; review LFS handling separately.", p)
		}
	}
	return ""
}

// handoffCommitMap copies (or renames) the filter-repo-emitted commit-map
// to wd.CommitMap(). On any failure (incl. missing source) it returns a
// human-readable warning rather than erroring — a missing commit-map only
// degrades the downstream remap step, it does not invalidate the rewrite.
func (r *Rewriter) handoffCommitMap(srcCommitMap string) string {
	info, err := os.Stat(srcCommitMap)
	if err != nil || info.IsDir() {
		return "no commit-map produced by filter-repo; remap step will be unable to translate SHAs."
	}
	dst := r.wd.CommitMap()
	if err := atomicfs.WriteFileAtomic(dst, func(w io.Writer) error {
		in, err := os.Open(srcCommitMap)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		_, err = io.Copy(w, in)
		return err
	}); err != nil {
		return fmt.Sprintf("failed to copy commit-map to %s: %v", dst, err)
	}
	return ""
}

// sanitizeUserFlags returns the argv tokens with any embedded callback
// body redacted. We never log or surface user-supplied script bodies.
// Both forms are handled: the inline "--x-callback=<body>" and the
// two-token "--x-callback <body>" (where the body is the following token).
func sanitizeUserFlags(flags []string) []string {
	out := make([]string, 0, len(flags))
	skipNext := false
	for _, t := range flags {
		if skipNext {
			out = append(out, "<redacted>")
			skipNext = false
			continue
		}
		if strings.HasPrefix(t, "--") && strings.HasSuffix(t, "-callback") {
			out = append(out, t)
			skipNext = true
			continue
		}
		if i := strings.IndexByte(t, '='); i >= 0 {
			name := t[:i]
			if strings.HasPrefix(name, "--") && strings.HasSuffix(name, "-callback") {
				out = append(out, name+"=<redacted>")
				continue
			}
		}
		out = append(out, t)
	}
	return out
}

// HumanBytes is re-exported from the output package as a convenience
// for callers that already import rewriter (tests, callers rendering
// Result fields). New code should import internal/output directly.
func HumanBytes(n int64) string { return output.HumanBytes(n) }
