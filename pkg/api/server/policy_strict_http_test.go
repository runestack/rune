package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/spf13/viper"
)

// A PolicyCreate/PolicyUpdate whose JSON body misspells a rule field, repeats
// namespace, or sets it empty/null must be refused — not decoded leniently and
// stored with an empty (= every) namespace. The check lives in the registered
// JSON codec, so this drives the whole dashboard path (buildHTTPHandler →
// transcoder → codec → handler → store) and then reads the store back: if the
// codec weren't wired in, the typo would store an empty-namespace rule and the
// clean-case assertion on the stored namespace would fail.
func policyBody(name, nsField string) string {
	return `{"policy":{"name":"` + name + `","rules":[{"resource":"secrets","verbs":["get"]` + nsField + `}]}}`
}

func TestPolicyStrictCodec_RefusesAndStoresNothing(t *testing.T) {
	viper.Set("auth.allow_remote_admin", true) // in-process transcoder call has no loopback peer
	t.Cleanup(func() { viper.Set("auth.allow_remote_admin", false) })
	env := newUITestEnv(t)

	cases := map[string]string{
		"misspelled namespace key": `,"namepsace":"team"`,
		"duplicate namespace":      `,"namespace":"team","namespace":""`,
		"explicit empty namespace": `,"namespace":""`,
		"null namespace":           `,"namespace":null`,
	}
	for name, nsField := range cases {
		t.Run(name, func(t *testing.T) {
			code := env.postJSON(t, generated.AdminService_PolicyCreate_FullMethodName, env.rootToken,
				policyBody("p-bad", nsField))
			// The codec refuses the decode; grpc-go wraps any codec-unmarshal error
			// as codes.Internal (server.go), so this surfaces as 500 with an
			// invalid_argument message rather than 400 — what matters is that it is
			// refused and nothing is stored.
			if code == http.StatusOK {
				t.Fatalf("a bad policy was accepted (code %d)", code)
			}
			if p, err := repos.NewPolicyRepo(env.st).Get(context.Background(), "p-bad"); err == nil && p != nil {
				t.Fatalf("a refused policy was still stored: %+v", p.Rules)
			}
		})
	}
}

func TestPolicyStrictCodec_StoresValidUnchanged(t *testing.T) {
	viper.Set("auth.allow_remote_admin", true)
	t.Cleanup(func() { viper.Set("auth.allow_remote_admin", false) })
	env := newUITestEnv(t)

	// name → (nsField, want stored namespace). A clean store reading back the
	// expected namespace is what fails if the strict codec isn't wired in.
	cases := map[string]struct{ nsField, want string }{
		"p-ok":      {`,"namespace":"team"`, "team"},
		"p-cluster": {``, ""},
		"p-star":    {`,"namespace":"*"`, "*"},
	}
	for policy, tc := range cases {
		t.Run(policy, func(t *testing.T) {
			code := env.postJSON(t, generated.AdminService_PolicyCreate_FullMethodName, env.rootToken,
				policyBody(policy, tc.nsField))
			if code != http.StatusOK {
				t.Fatalf("want 200, got %d", code)
			}
			stored, err := repos.NewPolicyRepo(env.st).Get(context.Background(), policy)
			if err != nil || stored == nil {
				t.Fatalf("a valid policy was not stored: %v", err)
			}
			if got := stored.Rules[0].Namespace; got != tc.want {
				t.Fatalf("stored namespace = %q, want %q", got, tc.want)
			}
		})
	}
}

// The regression that prompted the move from an HTTP middleware to the codec:
// a *framed* JSON body (application/grpc-web+json) got past the middleware. The
// codec sees every framing, so a framed typo is refused (nothing stored) while a
// framed clean request still stores — proving the framed path reaches the codec.
func TestPolicyStrictCodec_FramedGRPCWeb(t *testing.T) {
	viper.Set("auth.allow_remote_admin", true)
	t.Cleanup(func() { viper.Set("auth.allow_remote_admin", false) })
	env := newUITestEnv(t)

	typo := `{"policy":{"name":"f-typo","rules":[{"resource":"secrets","verbs":["get"],"namepsace":"team"}]}}`
	clean := `{"policy":{"name":"f-ok","rules":[{"resource":"secrets","verbs":["get"],"namespace":"team"}]}}`

	env.postFramed(t, generated.AdminService_PolicyCreate_FullMethodName, env.rootToken, typo)
	env.postFramed(t, generated.AdminService_PolicyCreate_FullMethodName, env.rootToken, clean)

	pr := repos.NewPolicyRepo(env.st)
	if p, err := pr.Get(context.Background(), "f-typo"); err == nil && p != nil {
		t.Fatalf("framed typo was stored: %+v", p.Rules)
	}
	p, err := pr.Get(context.Background(), "f-ok")
	if err != nil || p == nil {
		t.Fatalf("framed clean request did not store (framed path not reaching the codec?): %v", err)
	}
	if ns := p.Rules[0].Namespace; ns != "team" {
		t.Fatalf("framed clean stored namespace = %q, want \"team\"", ns)
	}
}

// postJSON issues a Connect unary-over-JSON POST and returns the HTTP status.
func (e *uiTestEnv) postJSON(t *testing.T, method, token, body string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/grpc/"+strings.TrimPrefix(method, "/"), bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// postFramed issues a gRPC-Web framed JSON POST (5-byte frame header + payload).
func (e *uiTestEnv) postFramed(t *testing.T, method, token, payload string) {
	t.Helper()
	frame := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/grpc/"+strings.TrimPrefix(method, "/"), bytes.NewReader(frame))
	req.Header.Set("Content-Type", "application/grpc-web+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do framed request: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
}

// PolicyUpdate rides the same strict codec as PolicyCreate (the codec's type
// switch names both). A separate test so dropping the *PolicyUpdateRequest case
// is noticed: a bad update body is refused and does not overwrite the stored
// rule, and a clean one decodes and is applied.
func TestPolicyStrictCodec_PolicyUpdateAlsoChecked(t *testing.T) {
	viper.Set("auth.allow_remote_admin", true)
	t.Cleanup(func() { viper.Set("auth.allow_remote_admin", false) })
	env := newUITestEnv(t)
	pr := repos.NewPolicyRepo(env.st)

	// Seed a policy to update (Update needs it to exist).
	if code := env.postJSON(t, generated.AdminService_PolicyCreate_FullMethodName, env.rootToken,
		policyBody("u-pol", `,"namespace":"team"`)); code != http.StatusOK {
		t.Fatalf("seed create: want 200, got %d", code)
	}
	// A bad update body is refused and leaves the stored rule untouched.
	if code := env.postJSON(t, generated.AdminService_PolicyUpdate_FullMethodName, env.rootToken,
		policyBody("u-pol", `,"namespace":""`)); code == http.StatusOK {
		t.Fatalf("a bad PolicyUpdate body was accepted (code %d)", code)
	}
	if p, err := pr.Get(context.Background(), "u-pol"); err != nil || p == nil || p.Rules[0].Namespace != "team" {
		t.Fatalf("a refused update changed the stored rule: %+v (err %v)", p, err)
	}
	// A clean update body decodes and is applied.
	if code := env.postJSON(t, generated.AdminService_PolicyUpdate_FullMethodName, env.rootToken,
		policyBody("u-pol", `,"namespace":"ops"`)); code != http.StatusOK {
		t.Fatalf("a clean PolicyUpdate was refused (code %d)", code)
	}
	if p, err := pr.Get(context.Background(), "u-pol"); err != nil || p == nil || p.Rules[0].Namespace != "ops" {
		t.Fatalf("a clean update was not applied: %+v (err %v)", p, err)
	}
}

// The empty-namespace check runs on every rule, not only the first: a typo in a
// later rule must be refused too.
func TestPolicyStrictCodec_ChecksEveryRule(t *testing.T) {
	viper.Set("auth.allow_remote_admin", true)
	t.Cleanup(func() { viper.Set("auth.allow_remote_admin", false) })
	env := newUITestEnv(t)
	pr := repos.NewPolicyRepo(env.st)

	twoRules := func(name, rule2ns string) string {
		return `{"policy":{"name":"` + name + `","rules":[` +
			`{"resource":"secrets","verbs":["get"],"namespace":"team"},` +
			`{"resource":"services","verbs":["list"]` + rule2ns + `}]}}`
	}
	// Empty namespace on the SECOND rule is refused; nothing stored.
	if code := env.postJSON(t, generated.AdminService_PolicyCreate_FullMethodName, env.rootToken,
		twoRules("r2-bad", `,"namespace":""`)); code == http.StatusOK {
		t.Fatalf("empty namespace on a later rule was accepted (code %d)", code)
	}
	if p, err := pr.Get(context.Background(), "r2-bad"); err == nil && p != nil {
		t.Fatalf("a refused multi-rule policy was stored: %+v", p.Rules)
	}
	// Both rules valid (the second cluster-wide via "*") → stored, second read back.
	if code := env.postJSON(t, generated.AdminService_PolicyCreate_FullMethodName, env.rootToken,
		twoRules("r2-ok", `,"namespace":"*"`)); code != http.StatusOK {
		t.Fatalf("a valid two-rule policy was refused (code %d)", code)
	}
	stored, err := pr.Get(context.Background(), "r2-ok")
	if err != nil || stored == nil || len(stored.Rules) != 2 || stored.Rules[1].Namespace != "*" {
		t.Fatalf("the second rule was not stored as written: %+v (err %v)", stored, err)
	}
}
