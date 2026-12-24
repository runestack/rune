package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/cli/utils"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/cobra"
)

var (
	lintStrict        bool
	lintQuiet         bool
	lintRecursive     bool
	lintExitOnFail    bool
	lintAutoFix       bool
	lintOutputFormat  string
	lintContextLines  int
	lintExpandContext bool
	lintValuesFiles   []string
	lintSetValues     []string
	lintReleaseName   string
)

// lintCmd represents the lint command
var lintCmd = &cobra.Command{
	Use:   "lint [file or directory]...",
	Short: "Validate YAML specifications and Rune configuration files",
	Long: `Lint Rune specs. Determines whether a file is a Rune config (runefile)
or a resource spec (castfile). Runs the appropriate validator and reports all
issues with helpful context.

A directory with a runeset.yaml is linted as a runeset: its casts are rendered
as 'rune cast' would, and checked after that. Examples:

  rune lint myservice.yaml
  rune lint ./my-runeset --values prod.yaml
  rune lint ./manifests --recursive
  rune lint examples/config/rune.yaml --format json`,
	Args: cobra.MinimumNArgs(1),
	RunE: runLintCmd,
}

func init() {
	rootCmd.AddCommand(lintCmd)

	lintCmd.Flags().BoolVar(&lintStrict, "strict", false, "Enable stricter validation rules (reserved)")
	lintCmd.Flags().BoolVar(&lintQuiet, "quiet", false, "Only show errors, no progress or success messages")
	lintCmd.Flags().BoolVarP(&lintRecursive, "recursive", "r", false, "Recursively process directories")
	lintCmd.Flags().BoolVar(&lintExitOnFail, "exit-on-fail", false, "Exit on first validation failure")
	lintCmd.Flags().BoolVar(&lintAutoFix, "fix", false, "Attempt to auto-fix simple issues when possible")
	lintCmd.Flags().StringVar(&lintOutputFormat, "format", "text", "Output format (text|json)")
	lintCmd.Flags().StringArrayVarP(&lintValuesFiles, "values", "f", nil, "Values file(s) to render a runeset with (repeatable; last wins)")
	lintCmd.Flags().StringArrayVar(&lintSetValues, "set", nil, "Values to render a runeset with (key=value; repeatable)")
	lintCmd.Flags().StringVar(&lintReleaseName, "release", "", "Release name to render a runeset with (default: the one in runeset.yaml)")
	lintCmd.Flags().IntVar(&lintContextLines, "context", 1, "Number of context lines to show around errors")
	lintCmd.Flags().BoolVar(&lintExpandContext, "expand-context", false, "Show more context around errors (equivalent to --context=3)")
}

func runLintCmd(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("at least one file or directory is required")
	}

	if lintExpandContext {
		lintContextLines = 3
	}

	// Expand inputs into a list of YAML file paths
	filesToLint, err := utils.ExpandFilePaths(args, lintRecursive)
	if err != nil {
		return err
	}
	if len(filesToLint) == 0 {
		return fmt.Errorf("no YAML files found to lint")
	}

	startTime := time.Now()
	opts := &castOptions{valuesFiles: lintValuesFiles, setValues: lintSetValues, releaseName: lintReleaseName}
	if len(lintValuesFiles)+len(lintSetValues)+len(lintReleaseName) > 0 &&
		!slices.ContainsFunc(filesToLint, func(f string) bool { return filepath.Base(f) == "runeset.yaml" }) {
		return fmt.Errorf("--values, --set and --release are for runesets, and there is none to lint")
	}
	units, skipped := lintUnits(filesToLint, opts)
	if !lintQuiet {
		for _, f := range skipped {
			fmt.Fprintf(os.Stderr, "%s not linted, as it's in a runeset but not one of its casts: %s\n", format.Dim("⚠"), f)
		}
	}
	totalErrorCount := 0
	totalFixCount := 0
	hasErrors := false

	// For JSON mode, aggregate all errors across files
	aggregated := struct {
		Files       []string                 `json:"files"`
		Errors      []format.ValidationError `json:"errors"`
		ErrorCount  int                      `json:"error_count"`
		FixCount    int                      `json:"fix_count"`
		Success     bool                     `json:"success"`
		TimeSeconds float64                  `json:"time"`
	}{Files: make([]string, 0), Errors: make([]format.ValidationError, 0)}

	for _, unit := range units {
		filePath := unit.path
		if lintOutputFormat == "text" && !lintQuiet {
			printFileLabel(filePath)
		}

		// Lint the file (handles detection, printing detailed errors, and autofix)
		formatter, fileFixes, readErr := unit.lint()
		if readErr != nil {
			if lintOutputFormat == "text" {
				fmt.Printf("%s %s\n", format.StatusSymbol(false), filePath)
			}
			return fmt.Errorf("error reading %s: %w", filePath, readErr)
		}
		totalFixCount += fileFixes

		// Finalize per-file reporting and aggregation
		if len(formatter.Errors) == 0 {
			if lintOutputFormat == "text" && !lintQuiet {
				fmt.Println("✓")
			}
		} else {
			hasErrors = true
			totalErrorCount += len(formatter.Errors)
			if lintOutputFormat == "text" {
				fmt.Println("❌")
				formatter.PrintErrorSummary()
			}
		}

		if lintOutputFormat == "json" {
			aggregated.Files = append(aggregated.Files, filePath)
			aggregated.Errors = append(aggregated.Errors, formatter.Errors...)
		}

		if lintExitOnFail && len(formatter.Errors) > 0 {
			break
		}
	}

	if lintOutputFormat == "json" {
		aggregated.ErrorCount = totalErrorCount
		aggregated.FixCount = totalFixCount
		aggregated.Success = totalErrorCount == 0
		aggregated.TimeSeconds = time.Since(startTime).Seconds()
		b, _ := json.MarshalIndent(aggregated, "", "  ")
		fmt.Println(string(b))
	} else {
		// Print overall stats in text mode
		format.PrintLintSummary(len(units), totalErrorCount, totalFixCount, time.Since(startTime))
	}

	if hasErrors || totalErrorCount > 0 {
		return fmt.Errorf("")
	}
	return nil
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// printFileLabel prints a dotted label for a file path
func printFileLabel(filePath string) {
	base := filepath.Base(filePath)
	label := fmt.Sprintf("- %-20s", base)
	dots := strings.Repeat(".", max(3, 35-len(label)))
	fmt.Printf("%s%s ", label, dots)
}

func newLintFormatter(filePath string, data []byte) *format.ErrorFormatter {
	formatter := format.NewErrorFormatter(filePath, data)
	formatter.ContextLines = lintContextLines
	formatter.OutputFormat = lintOutputFormat
	return formatter
}

// printLintWarnings prints advisory findings. They do not fail the file — they
// are things that are likely to disappoint, not things that are wrong, and a
// warning that breaks CI is a warning nobody keeps.
func printLintWarnings(cf *types.CastFile) {
	for _, w := range cf.LintWarnings() {
		printLintWarning(w)
	}
}

func printLintWarning(w string) {
	out := os.Stdout
	if lintOutputFormat == "json" {
		out = os.Stderr
	}
	fmt.Fprintf(out, "  %s %s\n", format.Dim("⚠"), w)
}

// lintFile detects file type, runs linting, prints detailed errors using the formatter,
// attempts autofix if enabled, and returns the formatter and number of fixes applied.
func lintFile(filePath string, data []byte) (*format.ErrorFormatter, int) {
	formatter := newLintFormatter(filePath, data)
	formatter.CanAutoFix = lintAutoFix

	// Initial detection and linting
	runDetectionAndLint := func() {
		isRunefile, detectErr := config.IsRunefile(filePath, formatter.FileData)
		if detectErr != nil {
			formatter.PrintError(fmt.Sprintf("failed to inspect file: %v", detectErr), formatter.ExtractLineNumber(detectErr.Error()))
			return
		}
		if isRunefile {
			// Judged by this CLI's copy of runed's config schema, so a CLI on
			// another release than the server can disagree about known keys.
			for _, f := range config.LintFile(filePath, formatter.FileData) {
				ln := f.Line
				if ln == 0 {
					ln = formatter.ExtractLineNumber(f.Message)
				}
				formatter.PrintError(f.Message, ln)
			}
			return
		}

		// Try parsing as cast file directly (AST-based, tolerant of duplicate keys)
		if cf, err := types.ParseCastFile(filePath, ""); err == nil {
			printLintWarnings(cf)
			if errs := cf.Lint(); len(errs) > 0 {
				for _, e := range errs {
					ln := formatter.ExtractLineNumber(e.Error())
					formatter.PrintError(e.Error(), ln)
				}
			}
			return
		}
		formatter.PrintError("unrecognized resource type: file does not appear to be a rune config or a resource cast file", 0)
	}

	runDetectionAndLint()

	// Attempt autofix and re-lint once
	totalFixes := 0
	if lintAutoFix && len(formatter.Errors) > 0 {
		anyFixed := false
		for _, valErr := range formatter.Errors {
			if fixed, newData := formatter.TryAutoFix(valErr.Message, valErr.LineNumber); fixed {
				if wErr := os.WriteFile(filePath, newData, 0o600); wErr == nil {
					anyFixed = true
					totalFixes++
					formatter.FixCount++
					//data = newData
					formatter.FileData = newData
				}
			}
		}
		if anyFixed {
			formatter.Errors = nil
			runDetectionAndLint()
		}
	}

	return formatter, totalFixes
}

// hasYAMLExtension checks if a file has a YAML extension
func hasYAMLExtension(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	return ext == ".yaml" || ext == ".yml"
}
