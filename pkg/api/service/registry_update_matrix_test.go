package service

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/spf13/viper"
)

// TestUpdateRegistry_Matrix pins the result of every stored-entry kind against
// every update-flag combination that makes sense, so a change to one update rule
// can't silently alter another kind. Each cell is the auth the runefile holds
// after the write, or REFUSED when the write is rejected and the stored entry is
// left untouched. Many cells repeat the previous release's behaviour — a partial
// update keeps the stored fields the command does not mention — while the cells
// that differ close the credential-handling gaps this branch fixes: a re-point to
// a different secret never carries the old seed, a lone username or password is
// refused (including as a re-point seed), --data is accepted only with
// --bootstrap-auth, and a bare --region keeps an ECR/GCP reference instead of
// dropping it.
//
// Layout: rows are the 11 stored kinds, columns the 17 commands, both named in
// storedKinds / commands. want[row][col] is the expected result for that cell.
func TestUpdateRegistry_Matrix(t *testing.T) {
	// OLD is the stored credential, NEW the one the command carries. The want
	// matrix spells these literally (oldsec / NEW), so keep them in step.
	const OLD, NEW = "oldsec", "NEW"

	// storedKinds are the 11 entries, in the order the want matrix expects. The
	// auth map is what the entry holds before the update.
	storedKinds := []struct {
		name string
		auth map[string]any
	}{
		{"basic-notype", map[string]any{"username": "alice", "password": OLD}},
		{"basic", map[string]any{"type": "basic", "username": "alice", "password": OLD}},
		{"token", map[string]any{"type": "token", "token": OLD}},
		{"basic-fromsecret", map[string]any{"type": "basic", "fromSecret": "sec"}},
		{"fromsecret-notype", map[string]any{"fromSecret": "sec"}},
		{"fromsecret-map", map[string]any{"fromSecret": map[string]any{"name": "sec", "namespace": "other"}}},
		{"bootstrap", map[string]any{
			"fromSecret": "bsec", "bootstrap": true, "manage": "update",
			"data": map[string]any{"username": "alice", "password": OLD}}},
		{"ecr", map[string]any{"type": "ecr", "region": "us-east-1"}},
		{"ecr-fromsecret", map[string]any{"type": "ecr", "region": "us-east-1", "fromSecret": "emptysec"}},
		{"gcp-fromsecret", map[string]any{"type": "gcp", "fromSecret": "emptysec"}},
		{"none", map[string]any{"type": "none"}},
	}

	// commands are the 17 updates, in the order the want matrix expects. Each
	// returns the auth config to send and, for --registry, a host override. The
	// CLI still sends an auth message there, just an empty one (no flags set), so
	// that command carries an empty RegistryAuthConfig, not nil.
	type cmd struct {
		label    string
		auth     *generated.RegistryAuthConfig
		registry string // non-empty only for --registry
	}
	commands := []cmd{
		{"--username bob --password NEW", &generated.RegistryAuthConfig{Username: "bob", Password: NEW}, ""},
		{"--token NEW", &generated.RegistryAuthConfig{Token: NEW}, ""},
		{"--type token --token NEW", &generated.RegistryAuthConfig{Type: "token", Token: NEW}, ""},
		{"--from-secret sec", &generated.RegistryAuthConfig{FromSecret: "sec"}, ""},
		{"--from-secret nsec --bootstrap-auth --data", &generated.RegistryAuthConfig{
			FromSecret: "nsec", Bootstrap: true, Data: map[string]string{"username": "bob", "password": NEW}}, ""},
		{"--data password=NEW", &generated.RegistryAuthConfig{Data: map[string]string{"password": NEW}}, ""},
		{"--type ecr --region eu-west-1", &generated.RegistryAuthConfig{Type: "ecr", Region: "eu-west-1"}, ""},
		{"--region eu-west-1 --from-secret emptysec", &generated.RegistryAuthConfig{Region: "eu-west-1", FromSecret: "emptysec"}, ""},
		{"--type gcp", &generated.RegistryAuthConfig{Type: "gcp"}, ""},
		{"--type none", &generated.RegistryAuthConfig{Type: "none"}, ""},
		{"--region eu-west-1", &generated.RegistryAuthConfig{Region: "eu-west-1"}, ""},
		{"--manage-auth ignore", &generated.RegistryAuthConfig{Manage: "ignore"}, ""},
		{"--registry newhost", &generated.RegistryAuthConfig{}, "newhost"},
		{"--type basic", &generated.RegistryAuthConfig{Type: "basic"}, ""},
		{"--from-secret emptysec", &generated.RegistryAuthConfig{FromSecret: "emptysec"}, ""},
		{"--username bob", &generated.RegistryAuthConfig{Username: "bob"}, ""},
		{"--password NEW", &generated.RegistryAuthConfig{Password: NEW}, ""},
	}

	// R is REFUSED: the write is rejected and the stored entry is left unchanged.
	const R = "REFUSED"
	// want[kind][command]; see storedKinds / commands for the axes.
	want := [][]string{
		// basic-notype
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=basic fromSecret=sec", "type=basic bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=ecr region=eu-west-1", "type=basic username=alice password=oldsec manage=ignore",
			"type=basic username=alice password=oldsec", "type=basic username=alice password=oldsec",
			R, "type=basic username=bob password=oldsec", "type=basic username=alice password=NEW"},
		// basic
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=basic fromSecret=sec", "type=basic bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=ecr region=eu-west-1", "type=basic username=alice password=oldsec manage=ignore",
			"type=basic username=alice password=oldsec", "type=basic username=alice password=oldsec",
			R, "type=basic username=bob password=oldsec", "type=basic username=alice password=NEW"},
		// token
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=token fromSecret=sec", "type=token bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=ecr region=eu-west-1", "type=token token=oldsec manage=ignore",
			"type=token token=oldsec", "type=basic", R, R, R},
		// basic-fromsecret
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=basic fromSecret=sec", "type=basic bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=ecr region=eu-west-1", "type=basic fromSecret=sec manage=ignore",
			"type=basic fromSecret=sec", "type=basic", R, R, R},
		// fromsecret-notype
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"fromSecret=sec", "bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=ecr region=eu-west-1", "fromSecret=sec manage=ignore",
			"fromSecret=sec", "type=basic", R, R, R},
		// fromsecret-map
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"fromSecret=sec", "bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=ecr region=eu-west-1", "fromSecret=other/sec manage=ignore",
			"fromSecret=other/sec", "type=basic", R, R, R},
		// bootstrap (carries manage=update throughout)
		{"type=basic username=bob password=NEW manage=update", "type=token token=NEW manage=update", "type=token token=NEW manage=update",
			"fromSecret=sec manage=update", "bootstrap fromSecret=nsec data.username=bob data.password=NEW manage=update",
			"bootstrap fromSecret=bsec data.username=alice data.password=NEW manage=update",
			"type=ecr region=eu-west-1 manage=update", "type=ecr region=eu-west-1 fromSecret=emptysec manage=update",
			"type=gcp manage=update", "type=none manage=update", "type=ecr region=eu-west-1 manage=update",
			"bootstrap fromSecret=bsec data.username=alice data.password=oldsec manage=ignore",
			"bootstrap fromSecret=bsec data.username=alice data.password=oldsec manage=update",
			"type=basic manage=update", R, R, R},
		// ecr
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=ecr region=us-east-1 fromSecret=sec", "type=ecr region=us-east-1 bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp region=us-east-1", "type=none",
			"type=ecr region=eu-west-1", "type=ecr region=us-east-1 manage=ignore",
			"type=ecr region=us-east-1", "type=basic", "type=ecr region=us-east-1 fromSecret=emptysec", R, R},
		// ecr-fromsecret
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=ecr region=us-east-1 fromSecret=sec", "type=ecr region=us-east-1 bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp region=us-east-1", "type=none",
			"type=ecr region=eu-west-1 fromSecret=emptysec", "type=ecr region=us-east-1 fromSecret=emptysec manage=ignore",
			"type=ecr region=us-east-1 fromSecret=emptysec", "type=basic", "type=ecr region=us-east-1 fromSecret=emptysec", R, R},
		// gcp-fromsecret
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=gcp fromSecret=sec", "type=gcp bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=gcp region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=gcp region=eu-west-1 fromSecret=emptysec", "type=gcp fromSecret=emptysec manage=ignore",
			"type=gcp fromSecret=emptysec", "type=basic", "type=gcp fromSecret=emptysec", R, R},
		// none
		{"type=basic username=bob password=NEW", "type=token token=NEW", "type=token token=NEW",
			"type=none fromSecret=sec", "type=none bootstrap fromSecret=nsec data.username=bob data.password=NEW",
			R, "type=ecr region=eu-west-1", "type=ecr region=eu-west-1 fromSecret=emptysec", "type=gcp", "type=none",
			"type=ecr region=eu-west-1", "type=none manage=ignore", "type=none", "type=basic", R, R, R},
	}

	for ki, sk := range storedKinds {
		for ci, c := range commands {
			t.Run(fmt.Sprintf("%s/%s", sk.name, c.label), func(t *testing.T) {
				runMatrixCell(t, sk.auth, c.auth, c.registry, want[ki][ci])
			})
		}
	}
}

// runMatrixCell applies one command to one stored kind and checks the result
// against exp ("REFUSED", or an assertAuthMatches spec).
func runMatrixCell(t *testing.T, storedAuth map[string]any, cmdAuth *generated.RegistryAuthConfig, registryOverride, exp string) {
	t.Helper()
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "sec", map[string]string{"username": "u", "password": "p"})
	seedSecret(t, st, "other", "sec", map[string]string{"username": "u", "password": "p"})
	seedSecret(t, st, "system", "emptysec", map[string]string{"note": "x"})
	svc := NewAdminService(st, log.GetDefaultLogger())

	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": copyAuthMap(storedAuth)}})

	req := &generated.RegistryConfig{Name: "r", Registry: "r.example.com", Auth: cmdAuth}
	if registryOverride != "" {
		req.Registry = registryOverride
	}
	_, err := svc.UpdateRegistry(context.Background(), &generated.UpdateRegistryRequest{Registry: req})

	if exp == "REFUSED" {
		if err == nil {
			t.Fatalf("want refusal, got success; auth=%v", authOfName(t, "r"))
		}
		if got := authOfName(t, "r"); !reflect.DeepEqual(got, normalizeAuthMap(copyAuthMap(storedAuth))) {
			t.Fatalf("refused write changed the entry: got=%v", got)
		}
		return
	}
	if err != nil {
		t.Fatalf("want %q, got error: %v", exp, err)
	}
	assertAuthMatches(t, authOfName(t, "r"), exp)
}

// assertAuthMatches checks the auth map against a compact spec: space-separated
// tokens type=X / username=X / password=X / token=X / region=X / manage=X,
// fromSecret=REF (compared by reference), bootstrap (present and true), and
// data.key=val. Any scalar credential field not named must be absent.
func assertAuthMatches(t *testing.T, got map[string]any, spec string) {
	t.Helper()
	wantScalar := map[string]string{}
	wantData := map[string]string{}
	wantFromSecret, wantBootstrap := "", false
	for _, tok := range strings.Fields(spec) {
		switch {
		case tok == "bootstrap":
			wantBootstrap = true
		case strings.HasPrefix(tok, "data."):
			kv := strings.SplitN(strings.TrimPrefix(tok, "data."), "=", 2)
			wantData[kv[0]] = kv[1]
		case strings.HasPrefix(tok, "fromSecret="):
			wantFromSecret = strings.TrimPrefix(tok, "fromSecret=")
		default:
			kv := strings.SplitN(tok, "=", 2)
			wantScalar[kv[0]] = kv[1]
		}
	}
	for _, k := range []string{"type", "username", "password", "token", "region", "manage"} {
		if asString(got[k]) != wantScalar[k] {
			t.Fatalf("field %q: want %q, got %q (full=%v)", k, wantScalar[k], asString(got[k]), got)
		}
	}
	if fromSecretRef(got["fromSecret"]) != wantFromSecret {
		t.Fatalf("fromSecret ref: want %q, got %q (full=%v)", wantFromSecret, fromSecretRef(got["fromSecret"]), got)
	}
	if boolOf(got["bootstrap"]) != wantBootstrap {
		t.Fatalf("bootstrap: want %v, got %v (full=%v)", wantBootstrap, boolOf(got["bootstrap"]), got)
	}
	gotData := map[string]string{}
	for k, v := range mapOf(got["data"]) {
		gotData[k] = asString(v)
	}
	if len(wantData) == 0 {
		if len(gotData) != 0 {
			t.Fatalf("data: want none, got %v", gotData)
		}
	} else if !reflect.DeepEqual(gotData, wantData) {
		t.Fatalf("data: want %v, got %v", wantData, gotData)
	}
}
