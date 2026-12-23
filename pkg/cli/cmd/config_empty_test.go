package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
)

// A config file without any context is as good as none: the first context can
// be saved to it.
func TestFirstContextInAConfigWithoutAny(t *testing.T) {
	for name, content := range map[string]string{
		"empty file":            "",
		"empty map":             "{}\n",
		"contexts not set":      "current-context: dev\n",
		"contexts has no value": "contexts:\n",
	} {
		for _, args := range [][]string{
			{"set", "dev", "--server", "host:7863", "--token", "t"},
			{"login", "dev", "--server", "host:7863", "--token", "t", "--no-verify"},
		} {
			t.Run(name+"/"+args[0], func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("RUNE_CLI_CONFIG", path)
				cmd := &cobra.Command{Use: "rune"}
				cmd.AddCommand(newContextSetCmd(), newLoginCmd())
				cmd.SetArgs(args)
				if err := cmd.Execute(); err != nil {
					t.Fatal(err)
				}
				cfg, err := loadContextConfig()
				if err != nil {
					t.Fatal(err)
				}
				if got := cfg.Contexts["dev"]; cfg.CurrentContext != "dev" || got.Server != "host:7863" || got.Token != "t" {
					t.Fatalf("saved %+v", cfg)
				}
			})
		}
	}
}
