//go:build linux

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/runestack/rune/pkg/upgrade"
)

// runApplyUpgrade is what root's copy of runed does: apply the staged upgrade,
// or with --resume, finish one that was cut short. Only systemd starts it.
func runApplyUpgrade(args []string, stderr io.Writer) int {
	var resume bool
	return runUpgradeHelper("apply-upgrade", args, stderr,
		func(fs *flag.FlagSet) {
			fs.BoolVar(&resume, "resume", false, "Finish or undo an interrupted upgrade")
		},
		func(staging string) error {
			a := upgrade.NewApplier(staging)
			if resume {
				return a.Resume(context.Background())
			}
			return a.Apply(context.Background())
		})
}

// runInstallUpgrader handles `runed install-upgrader`, which the installers run
// once so that this host can use `rune upgrade`.
func runInstallUpgrader(args []string, stderr io.Writer) int {
	return runUpgradeHelper("runed install-upgrader", args, stderr, nil, upgrade.InstallApplier)
}

func runUpgradeHelper(name string, args []string, stderr io.Writer, define func(*flag.FlagSet), run func(staging string) error) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	staging := fs.String("staging", "", "Directory runed stages upgrades in: <data-dir>/upgrade")
	if define != nil {
		define(fs)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *staging == "" {
		fmt.Fprintf(stderr, "%s: needs --staging, and no other arguments\n", name)
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintf(stderr, "%s: must run as root\n", name)
		return 1
	}
	if err := run(*staging); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}
