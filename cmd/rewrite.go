package cmd

import (
	"context"
	"fmt"

	"github.com/mona-actions/gh-history-rewrite-migration/internal/atomicfs"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/filterrepo"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/largefiles"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/output"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/remap"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/rewriter"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/workdir"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// rewriteCmd implements the standalone `rewrite` subcommand.
var rewriteCmd = &cobra.Command{
	Use:   "rewrite",
	Short: "Rewrite git history using filter-repo before import",
	Long: `Rewrite git history and remap metadata SHAs for the archives produced by 'export'.

This command runs two phases:
  1. git filter-repo on the bare repository (history rewrite)
  2. SHA remapping in metadata JSONs using the commit-map produced by filter-repo

Supports these optional, composable rewrite operations:
  - --strip-large-files  : strip blobs larger than --large-file-threshold
  - --analyze            : run filter-repo --analyze; with --strip-large-files,
                           strip whole flagged paths instead of individual blobs;
                           alone, print the report without changing history
  - --filter-repo-script : attach user callback scripts (kind via filename suffix)
  - --filter-repo-flag   : pass through arbitrary filter-repo flags

A confirmation gate (Gate 1) prompts before stripping; bypass with --yes.
After rewriting, the metadata archive is updated with remapped SHAs so
'migrate' only needs to import.`,
	RunE: runRewrite,
}

func init() {
	rewriteCmd.Flags().Bool("strip-large-files", false, "Strip blobs larger than --large-file-threshold from history (add --analyze for path-based stripping)")
	rewriteCmd.Flags().Bool("analyze", false, "Run git filter-repo --analyze. With --strip-large-files, strip whole paths flagged by the analysis (previous default behavior); alone, print the report without changing history")
	rewriteCmd.Flags().StringSlice("filter-repo-script", nil, "Path to a user filter-repo callback script (repeatable)")
	rewriteCmd.Flags().StringSlice("filter-repo-flag", nil, "Raw filter-repo flag/arg to pass through (repeatable)")
	rewriteCmd.Flags().StringSlice("pre-rewrite-script", nil, "Path to an executable that filters the raw git fast-export stream before filter-repo parses it (repeatable; for history that crashes the parser, e.g. malformed author idents)")
	rewriteCmd.Flags().StringArray("exclude-ref-pattern", nil, "Delete matching main-repo refs before rewriting (repeatable; full refs/ name with at most one recursive *)")
	_ = rewriteCmd.Flags().MarkHidden("exclude-ref-pattern")
	rewriteCmd.Flags().Bool("yes", false, "Skip the strip-confirmation prompt (Gate 1)")
	rewriteCmd.Flags().Bool("non-interactive", false, "Error rather than prompt when a gate would block")

	rootCmd.AddCommand(rewriteCmd)
}

func runRewrite(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	stripFlag, _ := cmd.Flags().GetBool("strip-large-files")
	analyze, _ := cmd.Flags().GetBool("analyze")
	excludePatterns, _ := cmd.Flags().GetStringArray("exclude-ref-pattern")
	excludePatterns, err := rewriter.ValidateRefExclusions(ctx, excludePatterns, analyze, stripFlag)
	if err != nil {
		return err
	}

	if err := checkRequiredVars("WORK_DIR"); err != nil {
		return err
	}

	wd, err := workdir.New(resolveWorkDir(cmd))
	if err != nil {
		return fmt.Errorf("failed to initialize work directory: %w", err)
	}
	if err := wd.Lock(); err != nil {
		return err
	}
	defer func() {
		if uerr := wd.Unlock(); uerr != nil {
			output.Warn(fmt.Sprintf("failed to release work-dir lock: %v", uerr))
		}
	}()

	thresholdStr := viper.GetString("LARGE_FILE_THRESHOLD")
	threshold, err := largefiles.ParseThreshold(thresholdStr)
	if err != nil {
		return fmt.Errorf("invalid --large-file-threshold: %w", err)
	}

	scripts, _ := cmd.Flags().GetStringSlice("filter-repo-script")
	flags, _ := cmd.Flags().GetStringSlice("filter-repo-flag")
	preScripts, _ := cmd.Flags().GetStringSlice("pre-rewrite-script")
	yes, _ := cmd.Flags().GetBool("yes")
	nonInteractive, _ := cmd.Flags().GetBool("non-interactive")

	log := output.PackageLogger{}
	runner := filterrepo.New(filterrepo.DefaultExecer{}, log)
	analyzer := largefiles.New(runner, log, threshold)

	cfg := rewriter.Config{
		StripLargeFiles:    stripFlag,
		Analyze:            analyze,
		LargeFileThreshold: threshold,
		FilterRepoScripts:  scripts,
		FilterRepoFlags:    flags,
		PreRewriteScripts:  preScripts,
		ExcludeRefPatterns: excludePatterns,
		SkipConfirm:        yes,
		NonInteractive:     nonInteractive,
	}

	rw := rewriter.New(wd, runner, analyzer, log, cfg)
	res, err := rw.Run(ctx)
	if err != nil {
		return err
	}
	if res != nil {
		res.Render(output.Table, output.Warn)
		// Report-only --analyze runs rewrite nothing, so there is no commit-map to remap.
		if res.AnalyzeOnly {
			return nil
		}
	}

	// Phase 2: remap metadata SHAs using the commit-map from filter-repo.
	if wd.HasCommitMap() {
		output.Info("Remapping commit SHAs in metadata archive...")
		remapper := remap.NewReal(output.PackageLogger{})
		remapIn := remap.Input{
			WorkDir:              wd,
			RawMetadataArchive:   wd.RawMetadataArchive(),
			CommitMapPath:        wd.CommitMap(),
			MetadataExtractedDir: wd.MetadataExtractedDir(),
		}
		remapRes, err := remapper.Run(ctx, remapIn)
		if err != nil {
			return fmt.Errorf("remap phase failed: %w", err)
		}
		for _, warning := range remapRes.Warnings {
			output.Warn(warning)
		}
		output.Info(fmt.Sprintf("Remap complete: %d commits remapped, %d files scanned",
			remapRes.CommitsRemapped, remapRes.FilesScanned))
	} else {
		output.Warn("no commit-map found; skipping metadata remap (filter-repo produced no rewrites)")
		// Copy the raw metadata archive so import still finds it.
		if err := atomicfs.CopyFile(wd.RawMetadataArchive(), wd.MetadataArchive()); err != nil {
			return fmt.Errorf("failed to copy metadata archive (re-run export if missing): %w", err)
		}
	}

	return nil
}
