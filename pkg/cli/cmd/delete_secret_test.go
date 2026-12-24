package cmd

import (
	"strings"
	"testing"
)

func TestIsUnreadableSecretErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"unrelated", errString("not found"), false},
		{"key wording", errString("rpc error: code = FailedPrecondition desc = the master key in file /x cannot decrypt this secret"), true},
		{"mixed case", errString("Secret exists but cannot be decrypted with the current MASTER KEY"), true},
	}
	for _, c := range cases {
		if got := isUnreadableSecretErr(c.err); got != c.want {
			t.Errorf("%s: isUnreadableSecretErr = %v, want %v", c.name, got, c.want)
		}
	}
}

// The secret confirm must not point at --force (which `rune delete secret`
// lacks); its hint names --yes instead.
func TestAskYesNoSecret(t *testing.T) {
	if ok, err := askYesNoSecret(strings.NewReader("y\n"), false, "Delete? "); err != nil || !ok {
		t.Fatalf("y answer: ok=%v err=%v", ok, err)
	}
	if ok, err := askYesNoSecret(strings.NewReader("n\n"), false, "Delete? "); err != nil || ok {
		t.Fatalf("n answer: ok=%v err=%v", ok, err)
	}
	_, err := askYesNoSecret(strings.NewReader("maybe\n"), false, "Delete? ")
	if err == nil || strings.Contains(err.Error(), "--force") {
		t.Fatalf("garbage answer: err=%v, want an error that doesn't mention --force", err)
	}
	if !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("hint should mention --yes, got %q", err.Error())
	}
}

type errString string

func (e errString) Error() string { return string(e) }
