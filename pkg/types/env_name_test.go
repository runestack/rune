package types

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const envValueMarker = "hunter2value"

var badEnvNames = []string{"", "=", "=A", "A=", "PASSWORD=" + envValueMarker, envValueMarker + "==", "A\x00B"}

func TestValidateEnvName(t *testing.T) {
	for _, name := range badEnvNames {
		err := ValidateEnvName(name)
		require.Error(t, err, "%q", name)
		assert.NotContains(t, err.Error(), envValueMarker)
	}
	// Names that containers accept stay allowed, however unusual.
	for _, name := range []string{"A", "a_b", "spring.datasource.url", "my-var", "1ST", "WITH SPACE"} {
		assert.NoError(t, ValidateEnvName(name), name)
	}
}

func TestValidate_RefusesBadEnvNames(t *testing.T) {
	for _, name := range badEnvNames {
		env := map[string]string{"OK": "x", name: envValueMarker}
		steps := []InitStep{{Name: "prepare", Image: "i", Command: "true", Env: env, RunIf: RunIf{Type: RunIfAlways}}}
		for where, err := range map[string]error{
			"service":           (&Service{ID: "1", Name: "web", Image: "i", Env: env}).Validate(),
			"service init step": (&Service{ID: "1", Name: "web", Image: "i", InitSteps: steps}).Validate(),
			"spec":              (&ServiceSpec{Name: "web", Image: "i", Env: env}).Validate(),
			"spec init step":    (&ServiceSpec{Name: "web", Image: "i", InitSteps: steps}).Validate(),
		} {
			require.Error(t, err, "%s: %q", where, name)
			assert.Contains(t, err.Error(), "env: a variable", where)
			assert.NotContains(t, err.Error(), envValueMarker, where)
			if strings.HasSuffix(where, "init step") {
				assert.Contains(t, err.Error(), "initSteps[0] (prepare)")
			}
		}
	}
}

func TestValidateNewEnvNames(t *testing.T) {
	bad := map[string]string{"": "x"}
	stored := &Service{Env: bad, InitSteps: []InitStep{{Name: "a", Env: bad}, {Name: "b"}}}

	assert.NoError(t, stored.ValidateNewEnvNames(stored), "unchanged")
	assert.NoError(t, (&Service{}).ValidateNewEnvNames(stored), "fixed")
	assert.NoError(t, (&Service{InitSteps: []InitStep{{Name: "b"}, {Name: "a", Env: bad}}}).ValidateNewEnvNames(stored), "reordered")

	assert.Error(t, (&Service{Env: map[string]string{"": "x", "A=": "y"}}).ValidateNewEnvNames(stored), "another bad name")
	assert.Error(t, (&Service{Env: bad}).ValidateNewEnvNames(&Service{}), "new on the service")
	assert.Error(t, (&Service{InitSteps: []InitStep{{Name: "b", Env: bad}}}).ValidateNewEnvNames(stored), "new on another step")
}

func TestParse_RefusesBadEnvNames(t *testing.T) {
	const head = "service:\n  name: web\n  image: i\n  scale: 1\n"
	const step = "  initSteps:\n    - name: prepare\n      image: i\n      command: \"true\"\n      runIf: {type: always}\n"
	for name, want := range map[string]string{
		`""`: "no name", "~": "no name", "null": "no name", `"PASSWORD=` + envValueMarker + `"`: `contains "="`,
	} {
		for where, body := range map[string]string{
			"env at line 7: ":                "  env:\n    OK: x\n    " + name + ": " + envValueMarker + "\n",
			"initSteps[0]: env at line 11: ": step + "      env:\n        " + name + ": " + envValueMarker + "\n",
		} {
			cf, err := ParseCastFileFromBytes([]byte(head+body), "default")
			require.NoError(t, err)
			errs := cf.Lint()
			require.Len(t, errs, 1, "%s in %s", name, where)
			assert.Contains(t, errs[0].Error(), where+"a variable")
			assert.Contains(t, errs[0].Error(), want)
			assert.NotContains(t, errs[0].Error(), envValueMarker)
		}
	}
}

func TestQuoteEnvName(t *testing.T) {
	assert.Equal(t, `"PASSWORD"`, QuoteEnvName("PASSWORD"))
	assert.Equal(t, `""`, QuoteEnvName(""))
	assert.NotContains(t, QuoteEnvName("PASSWORD="+envValueMarker), "PASSWORD")
}

// A rollback brings back what was accepted before.
func TestValidateRestored_AcceptsBadEnvNames(t *testing.T) {
	cast := []byte(`service:
  name: web
  image: i
  scale: 1
  env:
    ~: x
    "A=B": x
  initSteps:
    - name: prepare
      image: i
      command: "true"
      runIf: {type: always}
      env: {"": x}
`)
	cf, err := ParseCastFileFromBytes(cast, "default")
	require.NoError(t, err)
	require.NotEmpty(t, cf.Lint())
	cf.SetRestored()
	require.Empty(t, cf.Lint())
	services, err := cf.GetServices()
	require.NoError(t, err)
	require.Error(t, services[0].Validate())
	require.NoError(t, services[0].ValidateRestored())

	require.Contains(t, services[0].InitSteps[0].Env, "", "it only checks")

	services[0].Image = ""
	require.Error(t, services[0].ValidateRestored(), "the rest is still checked")
}

func TestCheckEnvNames_ReportsTheFirstByName(t *testing.T) {
	for range 20 {
		require.ErrorContains(t, validateEnvNames(map[string]string{"B=": "", "A\x00": "", "OK": ""}, nil), "NUL")
	}
}
