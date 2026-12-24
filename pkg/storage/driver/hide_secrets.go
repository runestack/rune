package driver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/runestack/rune/pkg/types"
)

// hiding removes values that come from secrets from a driver's errors. Those
// end up in the status and events of volumes, snapshots and instances and in
// the log, where people read them who may not read secrets.
type hiding struct{ Driver }

func (h hiding) unwrap() Driver { return h.Driver }

// As returns d as an optional interface, such as SnapshotCleaner, if the driver
// implements it. A type assertion on d itself would miss those that hiding
// doesn't have. Their methods are called as they are, which is fine as long as
// they get no resolved parameters; one that does needs a wrapper like
// hidingReporter.
func As[T any](d Driver) (T, bool) {
	if t, ok := d.(T); ok {
		return t, true
	}
	if w, ok := d.(interface{ unwrap() Driver }); ok {
		return As[T](w.unwrap())
	}
	var none T
	return none, false
}

// hidingReporter is hiding for a driver that is also a UsageReporter.
type hidingReporter struct {
	hiding
	reporter UsageReporter
}

func hideSecrets(d Driver) Driver {
	if r, ok := d.(UsageReporter); ok {
		return hidingReporter{hiding{d}, r}
	}
	return hiding{d}
}

func (h hiding) Provision(ctx context.Context, opctx OpContext, req ProvisionRequest) (VolumeHandle, error) {
	handle, err := h.Driver.Provision(ctx, opctx, req)
	return handle, withoutSecrets(err, opctx)
}

func (h hiding) Delete(ctx context.Context, opctx OpContext, handle VolumeHandle) error {
	return withoutSecrets(h.Driver.Delete(ctx, opctx, handle), opctx)
}

func (h hiding) Attach(ctx context.Context, opctx OpContext, handle VolumeHandle, node NodeID) (DevicePath, error) {
	dev, err := h.Driver.Attach(ctx, opctx, handle, node)
	return dev, withoutSecrets(err, opctx)
}

func (h hiding) Detach(ctx context.Context, opctx OpContext, handle VolumeHandle, node NodeID) error {
	return withoutSecrets(h.Driver.Detach(ctx, opctx, handle, node), opctx)
}

func (h hiding) Mount(ctx context.Context, opctx OpContext, opts MountOpts) (MountTarget, error) {
	target, err := h.Driver.Mount(ctx, opctx, opts)
	return target, withoutSecrets(err, opctx)
}

func (h hiding) Unmount(ctx context.Context, opctx OpContext, target MountTarget) error {
	return withoutSecrets(h.Driver.Unmount(ctx, opctx, target), opctx)
}

func (h hiding) Snapshot(ctx context.Context, opctx OpContext, req SnapshotRequest) (SnapshotHandle, error) {
	handle, err := h.Driver.Snapshot(ctx, opctx, req)
	return handle, withoutSecrets(err, opctx)
}

func (h hiding) RestoreFromSnapshot(ctx context.Context, opctx OpContext, req RestoreRequest) (VolumeHandle, error) {
	handle, err := h.Driver.RestoreFromSnapshot(ctx, opctx, req)
	return handle, withoutSecrets(err, opctx)
}

func (h hiding) DeleteSnapshot(ctx context.Context, opctx OpContext, handle SnapshotHandle) error {
	return withoutSecrets(h.Driver.DeleteSnapshot(ctx, opctx, handle), opctx)
}

func (h hiding) Expand(ctx context.Context, opctx OpContext, handle VolumeHandle, newSize string) error {
	return withoutSecrets(h.Driver.Expand(ctx, opctx, handle, newSize), opctx)
}

func (h hidingReporter) Usage(ctx context.Context, opctx OpContext, handle VolumeHandle) (uint64, uint64, error) {
	used, capacity, err := h.reporter.Usage(ctx, opctx, handle)
	return used, capacity, withoutSecrets(err, opctx)
}

// hiddenError still unwraps to the original, for errors.Is.
type hiddenError struct {
	msg string
	err error
}

func (e *hiddenError) Error() string { return e.msg }
func (e *hiddenError) Unwrap() error { return e.err }

// minAnywhere is the length from which a value is hidden wherever it stands.
// Shorter ones are often ordinary words, so they are only hidden after a "="
// and in quotes.
const minAnywhere = 8

// withoutSecrets puts the reference back where err repeats what it resolved to.
func withoutSecrets(err error, opctx OpContext) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secretForms(opctx) {
		if len(s.value) >= minAnywhere {
			msg = strings.ReplaceAll(msg, s.value, s.shown)
			continue
		}
		asValue := regexp.MustCompile(`(["=])` + regexp.QuoteMeta(s.value) + `(\W|$)`)
		msg = asValue.ReplaceAllString(msg, "${1}"+strings.ReplaceAll(s.shown, "$", "$$")+"${2}")
	}
	if msg == err.Error() {
		return err
	}
	return &hiddenError{msg: msg, err: err}
}

type secretForm struct{ value, shown string }

// secretForms returns the ways a driver may write each value that comes from a
// secret, the longest first, as one can be a part of another.
func secretForms(opctx OpContext) []secretForm {
	var forms []secretForm
	visible := visibleText(opctx)
	for name, value := range opctx.Parameters {
		written, literal := asWritten(opctx, name, value)
		if literal {
			continue
		}
		var candidates []string
		for _, text := range append(partsOf(value), value, strings.TrimSpace(value)) {
			quoted := strconv.Quote(text)
			asJSON, _ := json.Marshal(text)
			candidates = append(candidates, text, quoted[1:len(quoted)-1], string(asJSON[1:len(asJSON)-1]),
				url.QueryEscape(text), url.PathEscape(text))
		}
		if abs, err := filepath.Abs(value); err == nil {
			candidates = append(candidates, abs)
		}
		for _, v := range candidates {
			// What anyone can read in the volume is no secret, and a gap there
			// would tell that the secret is the same.
			if v != "" && !strings.Contains(visible, v) {
				forms = append(forms, secretForm{v, "[" + written + "]"})
			}
		}
	}
	slices.SortFunc(forms, func(a, b secretForm) int {
		return cmp.Or(len(b.value)-len(a.value), strings.Compare(a.value, b.value), strings.Compare(a.shown, b.shown))
	})
	return forms
}

// partsOf returns what a message may repeat on its own of a key file: its lines
// and, if it's JSON, the strings in it. Short ones are often ordinary words.
func partsOf(value string) []string {
	var parts []string
	add := func(text string) {
		for line := range strings.Lines(text) {
			if line = strings.TrimSpace(line); len(line) >= minAnywhere {
				parts = append(parts, line)
			}
		}
	}
	add(value)
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			add(v)
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for _, e := range v {
				walk(e)
			}
		}
	}
	var decoded any
	if json.Unmarshal([]byte(value), &decoded) == nil {
		walk(decoded)
	}
	return parts
}

// asWritten returns a parameter as it stands in the volume or its class, and
// whether that is the value itself rather than a reference to a secret.
func asWritten(opctx OpContext, name, value string) (written string, literal bool) {
	var sources []map[string]string
	if v := opctx.Volume; v != nil {
		sources = append(sources, v.Parameters, v.DriverParameters)
	}
	if c := opctx.StorageClass; c != nil {
		sources = append(sources, c.Parameters)
	}
	written = fmt.Sprintf("parameter %q", name)
	for _, params := range slices.Backward(sources) {
		w, ok := params[name]
		if !ok {
			continue
		}
		if w == value {
			return w, true
		}
		if ref, err := types.ParseResourceRef(w); err == nil && ref.Type == types.ResourceTypeSecret {
			written = w
		}
	}
	return written, false
}

func visibleText(opctx OpContext) string {
	var shown struct {
		Volume types.Volume
		Class  types.StorageClass
	}
	if opctx.Volume != nil {
		shown.Volume = *opctx.Volume
		shown.Volume.Message = "" // may repeat an earlier error
	}
	if opctx.StorageClass != nil {
		shown.Class = *opctx.StorageClass
	}
	b, _ := json.Marshal(shown)
	return string(b)
}
