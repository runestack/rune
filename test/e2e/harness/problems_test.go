//go:build e2e
// +build e2e

package harness

import (
	"fmt"
	"strings"
	"testing"
)

func TestProblemsIn(t *testing.T) {
	log := "Using config file: {tmp}/runefile.toml\n" +
		`{"level":"INFO","message":"started","timestamp":"t0"}` +
		`{"level":"ERROR","message":"pull failed","error":"a {brace}","duration":118666,"timestamp":"t1"}` +
		"panic: {\n" +
		`{"level":"WARN","message":"slow","timestamp":"t2"}` +
		`{"level":"ERROR","message":"pull failed","error":"a {brace}","duration":97201,"timestamp":"t3"}` +
		`{"level":"ERROR","message":"pull failed","error":"another","duration":5,"timestamp":"t4"}`
	want := `t1 {"duration":118666,"error":"a {brace}","level":"ERROR","message":"pull failed"} (2 times)` + "\n" +
		`t2 {"level":"WARN","message":"slow"}` + "\n" +
		`t4 {"duration":5,"error":"another","level":"ERROR","message":"pull failed"}` + "\n"
	if got := problemsIn(log); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := problemsIn(`{"level":"INFO","message":"fine"}`); got != "" {
		t.Errorf("a clean log gave:\n%s", got)
	}
}

func TestProblemsIn_IsCapped(t *testing.T) {
	var log strings.Builder
	for i := range maxProblems + 5 {
		fmt.Fprintf(&log, `{"level":"WARN","message":"%d"}`, i)
	}
	got := problemsIn(log.String())
	if lines := strings.Count(got, "\n"); lines != maxProblems+1 || !strings.HasSuffix(got, "… and 5 more\n") {
		t.Errorf("got %d lines ending %q", lines, got[max(0, len(got)-40):])
	}
}
