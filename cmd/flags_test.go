package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

func TestAnalyzeFlags_DefinedOnMigrateAndRewrite(t *testing.T) {
	cases := map[string]func(string) bool{
		"migrate": func(f string) bool { return migrateCmd.Flags().Lookup(f) != nil },
		"rewrite": func(f string) bool { return rewriteCmd.Flags().Lookup(f) != nil },
	}
	for name, has := range cases {
		for _, flag := range []string{"analyze", "strip-large-files"} {
			if !has(flag) {
				t.Errorf("%s: missing --%s flag", name, flag)
			}
		}
	}

	for _, f := range []string{"analyze", "strip-large-files"} {
		if migrateCmd.Flags().Lookup(f).Usage != rewriteCmd.Flags().Lookup(f).Usage {
			t.Errorf("--%s help text differs between migrate and rewrite", f)
		}
	}
	if !strings.Contains(rewriteCmd.Long, "--analyze") {
		t.Error("rewrite Long help should document --analyze")
	}
}

// restoreSliceFlag resets a shared global Cobra flag after the test.
func restoreSliceFlag(t *testing.T, flag *pflag.Flag) {
	t.Helper()
	value := flag.Value.(pflag.SliceValue)
	old, changed := append([]string(nil), value.GetSlice()...), flag.Changed
	t.Cleanup(func() {
		_ = value.Replace(old)
		flag.Changed = changed
	})
}

func TestExcludeRefPattern_HiddenAndRepeatable(t *testing.T) {
	for _, cmd := range []*cobra.Command{migrateCmd, rewriteCmd} {
		t.Run(cmd.Name(), func(t *testing.T) {
			flag := cmd.Flags().Lookup("exclude-ref-pattern")
			if flag == nil || !flag.Hidden {
				t.Fatal("--exclude-ref-pattern must be registered and hidden")
			}
			if strings.Contains(cmd.UsageString(), "--exclude-ref-pattern") {
				t.Fatal("hidden flag appeared in normal help")
			}
			restoreSliceFlag(t, flag)
			flags := pflag.NewFlagSet("exclude-test", pflag.ContinueOnError)
			flags.AddFlag(flag)
			if err := flags.Parse([]string{"--exclude-ref-pattern", "refs/__gh__/*", "--exclude-ref-pattern", "refs/tags/a,b"}); err != nil {
				t.Fatal(err)
			}
			got, err := flags.GetStringArray("exclude-ref-pattern")
			if err != nil || len(got) != 2 || got[0] != "refs/__gh__/*" || got[1] != "refs/tags/a,b" {
				t.Fatalf("patterns = %q, err = %v", got, err)
			}
		})
	}
}

func TestExcludeRefPattern_ValidatedBeforeRequiredVars(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	for _, tc := range []struct {
		cmd *cobra.Command
		run func(*cobra.Command, []string) error
	}{
		{migrateCmd, runMigrate},
		{rewriteCmd, runRewrite},
	} {
		t.Run(tc.cmd.Name(), func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.Flags().AddFlagSet(tc.cmd.Flags())
			flag := cmd.Flags().Lookup("exclude-ref-pattern")
			restoreSliceFlag(t, flag)
			if err := cmd.Flags().Set("exclude-ref-pattern", "invalid"); err != nil {
				t.Fatal(err)
			}
			err := tc.run(cmd, nil)
			if err == nil || !strings.Contains(err.Error(), "invalid --exclude-ref-pattern") {
				t.Fatalf("error = %v, want pattern validation before required settings", err)
			}
		})
	}
}

func TestValidateAnalyzeLock(t *testing.T) {
	tests := []struct {
		analyze, strip, lock bool
		wantErr              bool
	}{
		{analyze: true, strip: false, lock: true, wantErr: true},
		{analyze: true, strip: false, lock: false},
		{analyze: true, strip: true, lock: true},
		{analyze: false, strip: false, lock: true},
		{analyze: false, strip: true, lock: true},
	}
	for _, tt := range tests {
		err := validateAnalyzeLock(tt.analyze, tt.strip, tt.lock)
		if (err != nil) != tt.wantErr {
			t.Errorf("validateAnalyzeLock(analyze=%v, strip=%v, lock=%v) err=%v, wantErr=%v",
				tt.analyze, tt.strip, tt.lock, err, tt.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "--lock-repositories") {
			t.Errorf("error should mention --lock-repositories: %v", err)
		}
	}
}
