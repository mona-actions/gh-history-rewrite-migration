package rewriter

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mona-actions/gh-history-rewrite-migration/internal/atomicfs"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/workdir"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hiddenRefPattern = "refs/__gh__/*"

func TestRefPatterns(t *testing.T) {
	for _, tc := range []struct {
		pattern, ref string
		match        bool
	}{
		{hiddenRefPattern, "refs/__gh__/svn/v4", true},
		{hiddenRefPattern, "refs/heads/main", false},
		{"refs/__gh__/*-wip", "refs/__gh__/svn/v4-wip", true},
		{"refs/__gh__/*-wip", "refs/__gh__/svn/v4", false},
		{"refs/heads/main", "refs/heads/main", true},
		{"refs/heads/main", "refs/heads/main/child", false},
		{"refs/heads/ab*bc", "refs/heads/abc", false},
	} {
		assert.Equal(t, tc.match, matchesRef(tc.pattern, tc.ref), "%s / %s", tc.pattern, tc.ref)
	}
	for _, pattern := range []string{"", "*", "HEAD", "refs/", "refs/*/*", "refs/?", "refs/[ab]", "refs/a\\b", "refs/a b", "refs/a\nb", "refs/a..b", "refs/a.lock", "refs//a"} {
		_, err := ValidateRefExclusions(context.Background(), []string{pattern}, false, false)
		require.ErrorContains(t, err, "--exclude-ref-pattern", pattern)
	}
	patterns, err := ValidateRefExclusions(context.Background(), []string{hiddenRefPattern, "refs/heads/a,b", hiddenRefPattern}, false, false)
	require.NoError(t, err)
	assert.Equal(t, []string{hiddenRefPattern, "refs/heads/a,b"}, patterns)
}

func TestRefExclusions_ReportOnlyRejectsBeforeExtraction(t *testing.T) {
	wd := newArchiveWorkDir(t, "foo.git")
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{Analyze: true, ExcludeRefPatterns: []string{hiddenRefPattern}}, false, false)
	_, err := r.Run(context.Background())
	require.ErrorContains(t, err, "report-only")
	assert.NoDirExists(t, wd.GitExtractedDir())
	assert.NoFileExists(t, wd.ExcludeRefPatternsFile())
}

func TestRefExclusions_ArchiveAndWiki(t *testing.T) {
	for _, explicitInput := range []bool{false, true} {
		t.Run(map[bool]string{false: "config", true: "input"}[explicitInput], func(t *testing.T) {
			wd, raw, keep, excluded, blob := refArchive(t)
			runner := &stubRunner{}
			r := makeRewriter(wd, runner, &stubAnalyzer{}, Config{}, false, false)
			var inputs []Input
			if explicitInput {
				inputs = []Input{{WorkDir: wd, ExcludeRefPatterns: []string{hiddenRefPattern, "refs/__gh__/svn/v4"}}}
			} else {
				r.cfg.ExcludeRefPatterns = []string{hiddenRefPattern}
			}
			res, err := r.Run(context.Background(), inputs...)
			require.NoError(t, err)
			assert.Empty(t, runner.combinedCalls, "ref exclusion alone must not rewrite surviving history")
			assert.Contains(t, res.Warnings, excludedMetadataWarning)
			assert.False(t, atomicfs.IsDirComplete(wd.GitExtractedDir()))
			assert.NoFileExists(t, wd.CommitMap())
			finalRoot := extractTarGz(t, wd.GitArchive())
			final, err := workdir.FindBareRepo(finalRoot)
			require.NoError(t, err)
			assert.Equal(t, "refs/heads/main\n", refOutput(t, final.Main, "", "for-each-ref", "--format=%(refname)"))
			assert.Equal(t, keep+"\n", refOutput(t, final.Main, "", "rev-parse", "refs/heads/main"))
			for _, oid := range []string{excluded, blob} {
				_, err := runRefGit(context.Background(), final.Main, []string{"cat-file", "-e", oid}, nil)
				assert.Error(t, err, "excluded-only object %s must not ship", oid)
			}
			assertDirFilesEqual(t, filepath.Join(raw, "repositories", "Acme", "foo.wiki.git"), final.Wiki)
			assert.NoFileExists(t, filepath.Join(finalRoot, ".exclude-ref-patterns.json"))
		})
	}
}

func TestRefExclusions_SymbolicRefs(t *testing.T) {
	for _, tc := range []struct {
		name, alias, target, pattern, wantErr string
	}{
		{"selected alias", "refs/__gh__/alias", "refs/heads/main", "refs/__gh__/alias", ""},
		{"retained alias", "refs/heads/alias", "refs/__gh__/svn/v4", hiddenRefPattern, "retained symbolic ref"},
		{"retained alias chain", "refs/heads/alias", "refs/__gh__/alias", "refs/__gh__/alias", "retained symbolic ref"},
		{"HEAD", "", "", "refs/heads/main", "symbolic HEAD"},
		{"all refs", "", "", "refs/*", "every resolvable ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wd, root, keep, _, _ := refArchive(t)
			repos, err := workdir.FindBareRepo(root)
			require.NoError(t, err)
			if tc.alias != "" {
				if tc.target == "refs/__gh__/alias" {
					refOutput(t, repos.Main, "", "symbolic-ref", tc.target, "refs/heads/main")
				}
				refOutput(t, repos.Main, "", "symbolic-ref", tc.alias, tc.target)
				writeTarGz(t, root, wd.RawGitArchive())
			}
			r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{tc.pattern}}, false, false)
			_, err = r.Run(context.Background())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.NoFileExists(t, wd.GitArchive())
				return
			}
			require.NoError(t, err)
			final, err := workdir.FindBareRepo(extractTarGz(t, wd.GitArchive()))
			require.NoError(t, err)
			assert.Equal(t, keep+"\n", refOutput(t, final.Main, "", "rev-parse", tc.target))
			assert.NotContains(t, refOutput(t, final.Main, "", "for-each-ref", "--format=%(refname)"), tc.alias)
		})
	}
}

func TestRefExclusions_DanglingRefsAreNotRepaired(t *testing.T) {
	wd, root, _, _, _ := refArchive(t)
	repos, err := workdir.FindBareRepo(root)
	require.NoError(t, err)
	refOutput(t, repos.Main, "", "symbolic-ref", "refs/__gh__/dangling", "refs/heads/missing")
	writeTarGz(t, root, wd.RawGitArchive())
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{"refs/__gh__/dangling"}}, false, false)
	_, err = r.Run(context.Background())
	require.NoError(t, err)
	final, err := workdir.FindBareRepo(extractTarGz(t, wd.GitArchive()))
	require.NoError(t, err)
	assert.Equal(t, "refs/heads/missing\n", refOutput(t, final.Main, "", "symbolic-ref", "refs/__gh__/dangling"))
}

func TestRefExclusions_PreservesUnicodeRefNames(t *testing.T) {
	wd, root, keep, _, _ := refArchive(t)
	repos, err := workdir.FindBareRepo(root)
	require.NoError(t, err)
	name := "refs/tags/retained\u00a0tag"
	refOutput(t, repos.Main, "", "update-ref", name, keep)
	writeTarGz(t, root, wd.RawGitArchive())
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{hiddenRefPattern}}, false, false)
	_, err = r.Run(context.Background())
	require.NoError(t, err)
	final, err := workdir.FindBareRepo(extractTarGz(t, wd.GitArchive()))
	require.NoError(t, err)
	assert.Equal(t, keep+"\n", refOutput(t, final.Main, "", "rev-parse", name))
}

func TestRefExclusions_TransactionFailureAndRetry(t *testing.T) {
	wd, _, keep, excluded, _ := refArchive(t)
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{hiddenRefPattern}}, false, false)
	r.refGit = func(ctx context.Context, bare string, args []string, stdin io.Reader) ([]byte, error) {
		if args[0] == "update-ref" {
			body, err := io.ReadAll(stdin)
			require.NoError(t, err)
			assert.Contains(t, string(body), "delete refs/__gh__/svn/v4 "+excluded)
			assert.Equal(t, []string{"update-ref", "--no-deref", "--stdin"}, args)
			refOutput(t, bare, "", "update-ref", "refs/__gh__/svn/v4", keep)
			return runRefGit(ctx, bare, args, strings.NewReader(string(body)))
		}
		return runRefGit(ctx, bare, args, stdin)
	}
	_, err := r.Run(context.Background())
	require.ErrorContains(t, err, "delete excluded refs")
	repos, err := workdir.FindBareRepo(wd.GitExtractedDir())
	require.NoError(t, err)
	assert.Equal(t, excluded+"\n", refOutput(t, repos.Main, "", "rev-parse", "refs/__gh__/svn/v4-wip-test"))
	assert.False(t, atomicfs.IsDirComplete(wd.GitExtractedDir()))
	assert.NoFileExists(t, wd.GitArchive())
	r.refGit = runRefGit
	_, err = r.Run(context.Background())
	require.NoError(t, err)
}

func TestRefExclusions_CleanupFailureAndRetry(t *testing.T) {
	for _, stage := range []string{"reflog", "gc"} {
		t.Run(stage, func(t *testing.T) {
			wd, _, _, _, _ := refArchive(t)
			r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{hiddenRefPattern}}, false, false)
			injected := errors.New("injected cleanup failure")
			r.refGit = func(ctx context.Context, dir string, args []string, stdin io.Reader) ([]byte, error) {
				if args[0] == stage {
					return nil, injected
				}
				return runRefGit(ctx, dir, args, stdin)
			}
			_, err := r.Run(context.Background())
			require.ErrorIs(t, err, injected)
			assert.NoFileExists(t, wd.GitArchive())
			assert.False(t, atomicfs.IsDirComplete(wd.GitExtractedDir()))
			r.refGit = runRefGit
			_, err = r.Run(context.Background())
			require.NoError(t, err)
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runRefGit(ctx, "", []string{"--version"}, nil)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestRefExclusions_RetryDropsStaleMap(t *testing.T) {
	for _, retryPatterns := range [][]string{{hiddenRefPattern}, nil} {
		wd, _, _, _, _ := refArchive(t)
		runner := &stubRunner{}
		r := makeRewriter(wd, runner, &stubAnalyzer{}, Config{
			ExcludeRefPatterns: []string{hiddenRefPattern},
			FilterRepoFlags:    []string{"--prune-empty", "never"},
		}, false, false)
		require.NoError(t, os.Mkdir(wd.GitArchive(), 0o755))
		_, err := r.Run(context.Background())
		require.ErrorContains(t, err, "write rewritten git archive")
		require.FileExists(t, wd.CommitMap())
		require.False(t, atomicfs.IsDirComplete(wd.GitExtractedDir()))
		require.NoError(t, os.Remove(wd.GitArchive()))
		r.cfg.FilterRepoFlags = nil
		r.cfg.ExcludeRefPatterns = retryPatterns
		_, err = r.Run(context.Background())
		require.NoError(t, err)
		assert.NoFileExists(t, wd.CommitMap(), "a ref-only retry must not reuse the failed attempt's map")
		assert.Len(t, runner.combinedCalls, 1)
		repos, err := workdir.FindBareRepo(extractTarGz(t, wd.GitArchive()))
		require.NoError(t, err)
		refs := refOutput(t, repos.Main, "", "for-each-ref", "--format=%(refname)")
		assert.Equal(t, len(retryPatterns) == 0, strings.Contains(refs, "refs/__gh__/svn/v4"))
	}
}

func TestRefExclusions_CachedPatterns(t *testing.T) {
	wd, _, _, _, _ := refArchive(t)
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{hiddenRefPattern, "refs/absent/*"}}, false, false)
	_, err := r.Run(context.Background())
	require.NoError(t, err)
	r.cfg.ExcludeRefPatterns = []string{"refs/absent/*", hiddenRefPattern, hiddenRefPattern}
	res, err := r.Run(context.Background())
	require.NoError(t, err)
	assert.Contains(t, res.Warnings, excludedMetadataWarning)
	for _, patterns := range [][]string{nil, {"refs/__gh__/svn/v4"}, {hiddenRefPattern, "refs/tags/*"}} {
		r.cfg.ExcludeRefPatterns = patterns
		_, err := r.Run(context.Background())
		require.ErrorContains(t, err, "fresh work directory")
	}
	r.cfg.ExcludeRefPatterns = []string{hiddenRefPattern}
	require.NoError(t, os.WriteFile(wd.ExcludeRefPatternsFile(), []byte("{"), 0o644))
	_, err = r.Run(context.Background())
	require.ErrorContains(t, err, "decode ref exclusion state")
	require.NoError(t, os.Remove(wd.ExcludeRefPatternsFile()))
	_, err = r.Run(context.Background())
	require.ErrorContains(t, err, "fresh work directory", "legacy completed archives did not apply exclusions")
}

func TestRefExclusions_ZeroMatchRetryDropsStaleMap(t *testing.T) {
	wd, _, _, _, _ := refArchive(t)
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{
		ExcludeRefPatterns: []string{"refs/absent/*"},
		FilterRepoFlags:    []string{"--prune-empty", "never"},
	}, false, false)
	require.NoError(t, os.Mkdir(wd.GitArchive(), 0o755))
	_, err := r.Run(context.Background())
	require.ErrorContains(t, err, "write rewritten git archive")
	assert.False(t, atomicfs.IsDirComplete(wd.GitExtractedDir()))
	require.FileExists(t, wd.CommitMap())
	require.NoError(t, os.Remove(wd.GitArchive()))
	r.cfg.FilterRepoFlags = nil
	_, err = r.Run(context.Background())
	require.NoError(t, err)
	assert.NoFileExists(t, wd.CommitMap())
}

func TestRefExclusions_RecreatedRefPreventsArchive(t *testing.T) {
	wd, _, keep, _, _ := refArchive(t)
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{hiddenRefPattern}}, false, false)
	inventories := 0
	r.refGit = func(ctx context.Context, bare string, args []string, stdin io.Reader) ([]byte, error) {
		if args[0] == "for-each-ref" {
			inventories++
			if inventories == 2 {
				refOutput(t, bare, "", "update-ref", "refs/__gh__/recreated", keep)
			}
		}
		return runRefGit(ctx, bare, args, stdin)
	}
	_, err := r.Run(context.Background())
	require.ErrorContains(t, err, "recreated excluded ref")
	assert.NoFileExists(t, wd.GitArchive())
	assert.False(t, atomicfs.IsDirComplete(wd.GitExtractedDir()))
}

func TestRefExclusions_SentinelMustBeRemovable(t *testing.T) {
	wd, _, _, _, _ := refArchive(t)
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{hiddenRefPattern}}, false, false)
	repos, err := r.extractRepos()
	require.NoError(t, err)
	sentinel := filepath.Join(wd.GitExtractedDir(), ".complete")
	require.NoError(t, os.Remove(sentinel))
	require.NoError(t, os.Mkdir(sentinel, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sentinel, "blocker"), nil, 0o644))
	_, err = r.Run(context.Background())
	require.ErrorContains(t, err, "remove completion sentinel")
	assert.Contains(t, refOutput(t, repos.Main, "", "for-each-ref", "--format=%(refname)"), "refs/__gh__/svn/v4")
	assert.NoFileExists(t, wd.GitArchive())
}

func TestRefExclusions_PreservesExtractedInputsForRetry(t *testing.T) {
	wd, _, _, _, _ := refArchive(t)
	r := makeRewriter(wd, &stubRunner{}, &stubAnalyzer{}, Config{ExcludeRefPatterns: []string{hiddenRefPattern}}, false, false)
	_, err := r.extractRepos()
	require.NoError(t, err)
	require.NoError(t, os.Remove(wd.RawGitArchive()))
	require.NoError(t, os.MkdirAll(wd.MetadataExtractedDir(), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wd.MetadataExtractedDir(), "issues_000001.json"), []byte("[]"), 0o644))
	require.NoError(t, atomicfs.MarkDirComplete(wd.MetadataExtractedDir()))
	injected := errors.New("injected GC failure")
	r.refGit = func(ctx context.Context, dir string, args []string, stdin io.Reader) ([]byte, error) {
		if args[0] == "gc" {
			return nil, injected
		}
		return runRefGit(ctx, dir, args, stdin)
	}
	_, err = r.Run(context.Background())
	require.ErrorIs(t, err, injected)
	require.FileExists(t, wd.RawGitArchive())
	require.FileExists(t, wd.RawMetadataArchive())
	original, err := workdir.FindBareRepo(extractTarGz(t, wd.RawGitArchive()))
	require.NoError(t, err)
	assert.Contains(t, refOutput(t, original.Main, "", "for-each-ref", "--format=%(refname)"), "refs/__gh__/svn/v4")
	r.refGit = runRefGit
	_, err = r.Run(context.Background())
	require.NoError(t, err)
}

func refOutput(t *testing.T, bare, input string, args ...string) string {
	t.Helper()
	out, err := runRefGit(context.Background(), bare, args, strings.NewReader(input))
	require.NoError(t, err)
	return string(out)
}

func refArchive(t *testing.T) (wd *workdir.WorkDir, root, keep, excluded, blob string) {
	t.Helper()
	wd = newArchiveWorkDir(t, "foo.git", "foo.wiki.git")
	root = extractTarGz(t, wd.RawGitArchive())
	repos, err := workdir.FindBareRepo(root)
	require.NoError(t, err)
	refOutput(t, repos.Main, "", "symbolic-ref", "HEAD", "refs/heads/main")
	refOutput(t, repos.Main, "", "config", "user.name", "Ref Fixture")
	refOutput(t, repos.Main, "", "config", "user.email", "fixture@example.invalid")
	keep = strings.TrimSpace(refOutput(t, repos.Main, "", "rev-parse", "refs/heads/main"))
	blob = strings.TrimSpace(refOutput(t, repos.Main, "excluded-only blob\n", "hash-object", "-w", "--stdin"))
	tree := strings.TrimSpace(refOutput(t, repos.Main, "100644 blob "+blob+"\tunique\n", "mktree"))
	excluded = strings.TrimSpace(refOutput(t, repos.Main, "", "commit-tree", tree, "-m", "excluded-only history"))
	for _, ref := range []string{"refs/__gh__/svn/v4", "refs/__gh__/svn/v4-wip-test"} {
		refOutput(t, repos.Main, "", "update-ref", ref, excluded)
	}
	refOutput(t, repos.Main, "", "pack-refs", "--all")
	refOutput(t, repos.Main, "", "repack", "-ad")
	writeTarGz(t, root, wd.RawGitArchive())
	return
}
