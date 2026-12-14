package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mona-actions/gh-history-rewrite-migration/internal/workdir"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func TestRewrite_RefsOnlyExclusionKeepsMetadataArchive(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	bare := filepath.Join(src, "repositories", "Acme", "foo.git")
	work := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "--bare", bare},
		{"init", "-q", work},
		{"-C", work, "-c", "user.name=t", "-c", "user.email=t@example.test", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "seed"},
		{"-C", work, "push", "-q", bare, "HEAD:refs/heads/main", "HEAD:refs/__gh__/hidden"},
		{"--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/main"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	wd, err := workdir.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("tar", "-czf", wd.RawGitArchive(), "-C", src, "repositories").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	if err := os.WriteFile(wd.RawMetadataArchive(), []byte("metadata"), 0o644); err != nil {
		t.Fatal(err)
	}

	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Setenv("GHHRM_WORK_DIR", root)
	viper.Set("WORK_DIR", root)
	viper.Set("LARGE_FILE_THRESHOLD", "100MB")
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.Flags().AddFlagSet(rewriteCmd.Flags())
	restoreSliceFlag(t, cmd.Flags().Lookup("exclude-ref-pattern"))
	if err := cmd.Flags().Set("exclude-ref-pattern", "refs/__gh__/*"); err != nil {
		t.Fatal(err)
	}

	if err := runRewrite(cmd, nil); err != nil {
		t.Fatalf("runRewrite: %v", err)
	}
	if got, err := os.ReadFile(wd.MetadataArchive()); err != nil || string(got) != "metadata" {
		t.Fatalf("metadata archive = %q, %v; want raw copy", got, err)
	}
}
