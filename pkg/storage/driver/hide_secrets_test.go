package driver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

// quotingDriver puts a parameter into each of its errors.
type quotingDriver struct{ format string }

var errQuoting = errors.New("quoting")

func (d quotingDriver) err(o OpContext) error {
	return fmt.Errorf(d.format+": %w", o.Parameters["token"], errQuoting)
}

func (quotingDriver) Name() string               { return "quoting" }
func (quotingDriver) Capabilities() Capabilities { return Capabilities{} }
func (d quotingDriver) Provision(_ context.Context, o OpContext, _ ProvisionRequest) (VolumeHandle, error) {
	return "", d.err(o)
}
func (d quotingDriver) Delete(_ context.Context, o OpContext, _ VolumeHandle) error { return d.err(o) }
func (d quotingDriver) Attach(_ context.Context, o OpContext, _ VolumeHandle, _ NodeID) (DevicePath, error) {
	return "", d.err(o)
}
func (d quotingDriver) Detach(_ context.Context, o OpContext, _ VolumeHandle, _ NodeID) error {
	return d.err(o)
}
func (d quotingDriver) Mount(_ context.Context, o OpContext, _ MountOpts) (MountTarget, error) {
	return "", d.err(o)
}
func (d quotingDriver) Unmount(_ context.Context, o OpContext, _ MountTarget) error { return d.err(o) }
func (d quotingDriver) Snapshot(_ context.Context, o OpContext, _ SnapshotRequest) (SnapshotHandle, error) {
	return "", d.err(o)
}
func (d quotingDriver) RestoreFromSnapshot(_ context.Context, o OpContext, _ RestoreRequest) (VolumeHandle, error) {
	return "", d.err(o)
}
func (d quotingDriver) DeleteSnapshot(_ context.Context, o OpContext, _ SnapshotHandle) error {
	return d.err(o)
}
func (d quotingDriver) Expand(_ context.Context, o OpContext, _ VolumeHandle, _ string) error {
	return d.err(o)
}

type quotingReporter struct{ quotingDriver }

func (d quotingReporter) Usage(_ context.Context, o OpContext, _ VolumeHandle) (uint64, uint64, error) {
	return 0, 0, d.err(o)
}

const ref = "secret:do.default.rune/token"

func withToken(value string) OpContext {
	return OpContext{
		Volume:     &types.Volume{Name: "data", Parameters: map[string]string{"token": ref}},
		Parameters: map[string]string{"token": value},
	}
}

// Every method that takes an OpContext is called, so that a new one can't be
// forgotten.
func TestNew_HidesSecretsInEveryError(t *testing.T) {
	for _, d := range []Driver{quotingDriver{"token %s refused"}, quotingReporter{quotingDriver{"token %s refused"}}} {
		name := t.Name() + reflect.TypeOf(d).Name()
		Register(name, func(map[string]any) (Driver, error) { return named{d, name}, nil })
	}
	calls := 0
	for _, d := range []Driver{hideSecrets(quotingDriver{"token %s refused"}), hideSecrets(quotingReporter{quotingDriver{"token %s refused"}})} {
		v := reflect.ValueOf(d)
		for i := range v.NumMethod() {
			m := v.Method(i)
			if m.Type().NumIn() < 2 || m.Type().In(1) != reflect.TypeFor[OpContext]() {
				continue
			}
			in := []reflect.Value{reflect.ValueOf(context.Background()), reflect.ValueOf(withToken("hunter2-value"))}
			for j := 2; j < m.Type().NumIn(); j++ {
				in = append(in, reflect.Zero(m.Type().In(j)))
			}
			out := m.Call(in)
			err := out[len(out)-1].Interface().(error)
			assert.EqualError(t, err, "token ["+ref+"] refused: quoting", v.Type().Method(i).Name)
			assert.ErrorIs(t, err, errQuoting)
			calls++
		}
	}
	assert.Equal(t, 21, calls)

	d, err := New(t.Name()+"quotingDriver", nil)
	require.NoError(t, err)
	_, err = d.Provision(context.Background(), withToken("hunter2-value"), ProvisionRequest{})
	assert.NotContains(t, err.Error(), "hunter2")
}

// named gives a driver the name it is registered under.
type named struct {
	Driver
	name string
}

func (n named) Name() string { return n.name }

type quotingCleaner struct {
	quotingDriver
	SnapshotCleaner
}

// The features behind an optional interface go missing without an error if a
// wrapped driver no longer shows that it has them.
func TestAs_FindsWhatAWrappedDriverHas(t *testing.T) {
	reporter, ok := As[UsageReporter](hideSecrets(quotingReporter{quotingDriver{"token %s"}}))
	require.True(t, ok)
	_, _, err := reporter.Usage(context.Background(), OpContext{Parameters: map[string]string{"token": "hunter2-value"}}, "")
	assert.NotContains(t, err.Error(), "hunter2", "the wrapper must stay in between")

	_, ok = As[SnapshotCleaner](hideSecrets(quotingCleaner{}))
	assert.True(t, ok)

	_, ok = As[UsageReporter](hideSecrets(quotingDriver{}))
	assert.False(t, ok, "a driver that isn't one must not look like one")
}

func TestWithoutSecrets(t *testing.T) {
	relative, err := filepath.Abs("a/b")
	require.NoError(t, err)
	class := &types.StorageClass{Name: "do", Parameters: map[string]string{"token": ref, "region": "fra1"}}
	for _, tc := range []struct {
		name, format, value string
		want                string
	}{
		{"anywhere", "Bearer %s refused", "hunter2-value", "Bearer [" + ref + "] refused"},
		{"quoted", "%q refused", "line one\nline two", `"[` + ref + `]" refused`},
		{"with a newline at the end", "got %.13s here", "hunter2 val/e\n", "got [" + ref + "] here"},
		{"in a URL", "GET /?t=hunter2%%2Fval%%2B%.0s: 401", "hunter2/val+", "GET /?t=[" + ref + "]: 401"},
		{"in a URL's path", "GET /hunter2%%20val%.0s: 404", "hunter2 val", "GET /[" + ref + "]: 404"},
		{"in JSON", `sent {"t":"hunter2\u0026\u003cval\u003e"}%.0s`, "hunter2&<val>", `sent {"t":"[` + ref + `]"}`},
		{"one line of it", "bad %.0s\"line-two&x\"", "{\n  \"line-two&x\"\n}\n", "bad [" + ref + "]"},
		{"one line of it, in JSON", `bad %.0s\"line-two\u0026x\"`, "{\n  \"line-two&x\"\n}\n", "bad [" + ref + "]"},
		{"a string in it", "Post \"https://a/token\"%.0s", `{"uris": [{"token_uri": "https://a/token"}]}`, `Post "[` + ref + `]"`},
		{"a field's name", "token_uri is missing%.0s", `{"token_uri": ""}`, "token_uri is missing"},
		{"a short string in it", `zone "ams3" is full%.0s`, `{"zone": "ams3"}`, `zone "ams3" is full`},
		{"as a path", "\"/srv/data\" isn't allowed%.0s", "/srv/x/../data", `"[` + ref + `]" isn't allowed`},
		{"as a relative path", "\"" + relative + "\" isn't allowed%.0s", "a/b", `"[` + ref + `]" isn't allowed`},
		{"short, quoted", "%q refused", "pw$1", `"[` + ref + `]" refused`},
		{"short, as a value", "token=%s refused", "1234", "token=[" + ref + "] refused"},
		{"short, part of a word", "volume%.0s refused", "use", "volume refused"},
		{"empty", "token %q is required", "", `token "" is required`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opctx := OpContext{StorageClass: class, Volume: &types.Volume{Name: "data"}, Parameters: map[string]string{"token": tc.value, "region": "fra1"}}
			assert.EqualError(t, withoutSecrets(fmt.Errorf(tc.format, tc.value), opctx), tc.want)
		})
	}

	same := errors.New(`region "a"-region-one refused`)
	literal := OpContext{
		StorageClass: &types.StorageClass{Parameters: map[string]string{"region": `"a"-region-one`}},
		Parameters:   map[string]string{"region": `"a"-region-one`},
	}
	assert.Same(t, same, withoutSecrets(same, literal), "a plain parameter")
	assert.NoError(t, withoutSecrets(nil, withToken("hunter2-value")))

	gone := OpContext{Volume: &types.Volume{DriverParameters: map[string]string{"token": ref}}, Parameters: map[string]string{"token": "hunter2-value"}}
	assert.EqualError(t, withoutSecrets(errors.New("hunter2-value refused"), gone), "["+ref+"] refused", "the class is gone")
	unknown := OpContext{Parameters: map[string]string{"a$1": "hunter2"}}
	assert.EqualError(t, withoutSecrets(errors.New("a=hunter2 refused"), unknown), `a=[parameter "a$1"] refused`, "nothing to compare with")

	own := withToken("data-volume")
	own.Volume.Name, own.Volume.Message = "data-volume", "not this field"
	assert.EqualError(t, withoutSecrets(errors.New("data-volume refused"), own), "data-volume refused", "also the volume's name")
	old := withToken("hunter2-value")
	old.Volume.Message = "hunter2-value refused"
	assert.EqualError(t, withoutSecrets(errors.New("hunter2-value refused"), old), "["+ref+"] refused", "an earlier message isn't public")

	named := withToken("data-class")
	named.StorageClass = &types.StorageClass{Name: "data-class"}
	assert.EqualError(t, withoutSecrets(errors.New("data-class refused"), named), "data-class refused", "also the class's name")

	both := withToken("hunter2-value")
	both.StorageClass = &types.StorageClass{Parameters: map[string]string{"token": "secret:class.default.rune/token"}}
	assert.EqualError(t, withoutSecrets(errors.New("hunter2-value refused"), both), "["+ref+"] refused", "the volume's goes before the class's")

	two := OpContext{
		Volume:     &types.Volume{Parameters: map[string]string{"token": ref, "long": "secret:b.default.rune/k"}},
		Parameters: map[string]string{"token": "hunter2-value", "long": "hunter2-value-longer"},
	}
	assert.EqualError(t, withoutSecrets(errors.New("hunter2-value-longer refused"), two), "[secret:b.default.rune/k] refused")
}
