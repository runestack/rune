package instance

import (
	"cmp"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/types"
)

// secretHidingRunner removes secrets from the errors of what starts an
// instance. Those end up in its status, events and the log.
type secretHidingRunner struct {
	runner.Runner
	secrets []string
	service *types.Service
}

func (r secretHidingRunner) Create(ctx context.Context, instance *types.Instance) error {
	return hideSecrets(r.Runner.Create(ctx, instance), r.secrets, r.service)
}

func (r secretHidingRunner) Start(ctx context.Context, instance *types.Instance) error {
	return hideSecrets(r.Runner.Start(ctx, instance), r.secrets, r.service)
}

func (r secretHidingRunner) RunInit(ctx context.Context, instance *types.Instance, step types.InitStep) (int, error) {
	code, err := r.Runner.RunInit(ctx, instance, step)
	return code, hideSecrets(err, r.secrets, r.service)
}

// hiddenSecretError still unwraps to the original, for errors.Is.
type hiddenSecretError struct {
	msg string
	err error
}

func (e *hiddenSecretError) Error() string { return e.msg }
func (e *hiddenSecretError) Unwrap() error { return e.err }

const (
	// Not a word, as the reason for a failure is derived from words in it.
	hiddenSecret = "***"
	// Shorter secrets, like "root" or "docker", are often ordinary words of the
	// message, and a gap in a known sentence says what stood there. So they are
	// only hidden after a "=" and in double quotes.
	minAnywhere = 8
)

func hideSecrets(err error, secrets []string, service *types.Service) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, v := range hideable(secrets, service) {
		if len(v) >= minAnywhere {
			msg = strings.ReplaceAll(msg, v, hiddenSecret)
			continue
		}
		asValue := regexp.MustCompile(`(["=])` + regexp.QuoteMeta(v) + `(\W|$)`)
		msg = asValue.ReplaceAllString(msg, "${1}"+hiddenSecret+"${2}")
	}
	if msg == err.Error() {
		return err
	}
	return &hiddenSecretError{msg: msg, err: err}
}

// hideable returns what to hide for secrets: each one, its lines if those are
// long, and how it looks quoted. What is in the service itself is left out, as a
// gap there would only tell that the secret is the same.
func hideable(secrets []string, service *types.Service) []string {
	var forms []string
	for _, v := range secrets {
		v = strings.TrimSpace(v)
		forms = append(forms, v, strings.Trim(strconv.Quote(v), `"`))
		for line := range strings.Lines(v) {
			if line = strings.TrimSpace(line); len(line) >= minAnywhere {
				forms = append(forms, line)
			}
		}
	}

	spec := *service
	spec.StatusReason, spec.StatusMessage, spec.Instances = "", "", nil // may repeat an earlier error
	asJSON, _ := json.Marshal(&spec)
	visible := string(asJSON)
	forms = slices.DeleteFunc(forms, func(v string) bool { return strings.Contains(visible, v) })

	// The longest first, as one can be a part of another.
	slices.SortFunc(forms, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return slices.Compact(forms)
}
