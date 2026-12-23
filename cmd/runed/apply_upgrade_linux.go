//go:build linux

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/runestack/rune/pkg/upgrade"
)

// runApplyUpgrade is what root's copy of runed does: apply the staged upgrade,
// or with --resume, finish one that was cut short. Only systemd starts it.
func runApplyUpgrade(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("apply-upgrade", flag.ContinueOnError)
	staging := fs.String("staging", "", "Directory runed stages upgrades in (required)")
	resume := fs.Bool("resume", false, "Finish or undo an interrupted upgrade")
	return runAsRoot(fs, args, stderr, func() error {
		a := upgrade.NewApplier(*staging)
		switch {
		case *staging == "":
			return errors.New("--staging is required")
		case *resume:
			return a.Resume(context.Background())
		default:
			return a.Apply(context.Background())
		}
	})
}

// runInstallUpgrader handles `runed install-upgrader`, which the installers run
// once so that this host can use `rune upgrade`.
func runInstallUpgrader(args []string, stderr io.Writer) int {
	return runAsRoot(flag.NewFlagSet("runed install-upgrader", flag.ContinueOnError), args, stderr, upgrade.InstallApplier)
}

func runAsRoot(fs *flag.FlagSet, args []string, stderr io.Writer, run func() error) int {
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", fs.Name(), fs.Arg(0))
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintf(stderr, "%s: must run as root\n", fs.Name())
		return 1
	}
	if err := run(); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", fs.Name(), err)
		return 1
	}
	return 0
}
