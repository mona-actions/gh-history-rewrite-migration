package rewriter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"unicode"

	"github.com/mona-actions/gh-commit-remap/pkg/archive"
	"github.com/mona-actions/gh-history-rewrite-migration/internal/atomicfs"
)

const excludedMetadataWarning = "excluded refs may contain commits referenced by metadata; SHAs absent from the commit-map remain unchanged and may cause import failures"

type refGitFn func(context.Context, string, []string, io.Reader) ([]byte, error)

func runRefGit(ctx context.Context, dir string, args []string, stdin io.Reader) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "safe.bareRepository=all"}, args...)...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w (stderr=%q)", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// ValidateRefExclusions returns sorted, unique patterns without modifying them.
func ValidateRefExclusions(ctx context.Context, patterns []string, analyze, strip bool) ([]string, error) {
	if len(patterns) > 0 && analyze && !strip {
		return nil, errors.New("--exclude-ref-pattern cannot be combined with report-only --analyze; add --strip-large-files or remove exclusions")
	}
	for _, pattern := range patterns {
		if !strings.HasPrefix(pattern, "refs/") || strings.Count(pattern, "*") > 1 ||
			strings.ContainsAny(pattern, "?[]\\") || strings.ContainsFunc(pattern, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
			return nil, fmt.Errorf("invalid --exclude-ref-pattern %q: use a full refs/ name with at most one recursive *", pattern)
		}
		if _, err := runRefGit(ctx, "", []string{"check-ref-format", "--refspec-pattern", pattern}, nil); err != nil {
			return nil, fmt.Errorf("invalid --exclude-ref-pattern %q: %w", pattern, err)
		}
	}
	normalized := slices.Clone(patterns)
	slices.Sort(normalized)
	return slices.Compact(normalized), nil
}

func matchesRef(pattern, ref string) bool {
	prefix, suffix, wildcard := strings.Cut(pattern, "*")
	if !wildcard {
		return pattern == ref
	}
	return len(ref) >= len(prefix)+len(suffix) && strings.HasPrefix(ref, prefix) && strings.HasSuffix(ref, suffix)
}

type gitRef struct {
	name, oid, target string
}

func (r *Rewriter) excludedRefs(ctx context.Context, bare string) (all, selected []gitRef, err error) {
	out, err := r.refGit(ctx, bare, []string{"for-each-ref", "--format=%(refname) %(objectname) %(symref)"}, nil)
	if err != nil {
		return nil, nil, err
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, " ", 3)
		if len(fields) != 3 || fields[0] == "" || fields[1] == "" {
			return nil, nil, fmt.Errorf("invalid git ref inventory line %q", line)
		}
		ref := gitRef{name: fields[0], oid: fields[1]}
		if fields[2] != "" {
			target, err := r.refGit(ctx, bare, []string{"symbolic-ref", "--no-recurse", ref.name}, nil)
			if err != nil {
				return nil, nil, err
			}
			ref.target = strings.TrimSuffix(string(target), "\n")
		}
		all = append(all, ref)
		for _, pattern := range r.cfg.ExcludeRefPatterns {
			if matchesRef(pattern, ref.name) {
				selected = append(selected, ref)
				break
			}
		}
	}
	return all, selected, nil
}

func (r *Rewriter) excludeRefs(ctx context.Context, bare string) error {
	if len(r.cfg.ExcludeRefPatterns) == 0 {
		return nil
	}
	all, selected, err := r.excludedRefs(ctx, bare)
	if err != nil {
		return err
	}
	r.info(fmt.Sprintf("excluding refs in %s matching %q", bare, r.cfg.ExcludeRefPatterns))
	if len(selected) == 0 {
		r.warn("no resolvable refs matched --exclude-ref-pattern; deleted 0 refs")
		return nil
	}
	if len(selected) == len(all) {
		return errors.New("--exclude-ref-pattern would delete every resolvable ref")
	}
	deleting := make(map[string]bool, len(selected))
	for _, ref := range selected {
		deleting[ref.name] = true
	}
	head, err := r.refGit(ctx, bare, []string{"symbolic-ref", "--quiet", "--no-recurse", "HEAD"}, nil)
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return err
		}
	}
	if deleting[strings.TrimSuffix(string(head), "\n")] {
		return errors.New("--exclude-ref-pattern would delete the symbolic HEAD target")
	}
	for _, ref := range all {
		if !deleting[ref.name] && deleting[ref.target] {
			return fmt.Errorf("--exclude-ref-pattern would leave retained symbolic ref %s dangling", ref.name)
		}
	}
	var transaction strings.Builder
	transaction.WriteString("start\n")
	for _, ref := range selected {
		r.info("excluding ref " + ref.name)
		fmt.Fprintf(&transaction, "delete %s %s\n", ref.name, ref.oid)
	}
	transaction.WriteString("prepare\ncommit\n")
	if _, err := r.refGit(ctx, bare, []string{"update-ref", "--no-deref", "--stdin"}, strings.NewReader(transaction.String())); err != nil {
		return fmt.Errorf("delete excluded refs: %w", err)
	}
	r.info(fmt.Sprintf("deleted %d refs in %s", len(selected), bare))
	for _, args := range [][]string{
		{"reflog", "expire", "--expire=now", "--all"},
		{"gc", "--prune=now"},
	} {
		if _, err := r.refGit(ctx, bare, args, nil); err != nil {
			return fmt.Errorf("clean excluded ref objects: %w", err)
		}
	}
	return nil
}

func (r *Rewriter) readRefExclusions() ([]string, bool, error) {
	data, err := os.ReadFile(r.wd.ExcludeRefPatternsFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read ref exclusion state: %w", err)
	}
	var patterns []string
	if err := json.Unmarshal(data, &patterns); err != nil {
		return nil, false, fmt.Errorf("decode ref exclusion state: %w", err)
	}
	return patterns, true, nil
}

func (r *Rewriter) writeRefExclusions() error {
	return atomicfs.WriteFileAtomic(r.wd.ExcludeRefPatternsFile(), func(w io.Writer) error {
		return json.NewEncoder(w).Encode(r.cfg.ExcludeRefPatterns)
	})
}

// Combined exports initially keep only extracted inputs; preserve them before mutation.
func (r *Rewriter) preserveRefInputs(hasRefState bool) error {
	for _, input := range []struct{ archive, dir string }{
		{r.wd.RawGitArchive(), r.wd.GitExtractedDir()},
		{r.wd.RawMetadataArchive(), r.wd.MetadataExtractedDir()},
	} {
		if _, err := os.Stat(input.archive); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat raw archive %s: %w", input.archive, err)
		}
		if !atomicfs.IsDirComplete(input.dir) {
			continue
		}
		if hasRefState {
			return fmt.Errorf("raw archive %s is missing after an exclusion attempt; use a fresh work directory", input.archive)
		}
		if err := atomicfs.WriteFileAtomicPath(input.archive, func(partial string) error {
			return archive.ReTarDir(input.dir, partial)
		}); err != nil {
			return fmt.Errorf("preserve raw archive %s before ref exclusion: %w", input.archive, err)
		}
	}
	return nil
}

func removeRewriteArtifact(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale rewrite artifact %s: %w", path, err)
	}
	return nil
}
