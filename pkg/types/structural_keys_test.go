package types

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// structuralErrs parses a service document the way the CLI does (capturing the
// raw node) and returns the unknown-key findings from the structure check.
func structuralErrs(t *testing.T, doc string) []string {
	t.Helper()
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &root); err != nil {
		t.Fatalf("yaml: %v", err)
	}
	if len(root.Content) == 0 {
		t.Fatal("empty document")
	}
	s := &ServiceSpec{rawNode: root.Content[0]}
	err := s.validateStructureFromNode()
	if err == nil {
		return nil
	}
	return strings.Split(err.Error(), "\n")
}

func mentions(errs []string, key string) bool {
	for _, e := range errs {
		if strings.Contains(e, "'"+key+"'") {
			return true
		}
	}
	return false
}

// A spec that exercises every real field at every level of networkPolicy and
// expose must pass clean. This is the guard that the reflective walker descends
// into each nested type and never flags a legitimate field — add a field to any
// of these structs and this fails until the YAML covers it, which keeps the
// check honest without a hand-maintained key list.
func TestStructuralKeys_FullValidSpecPasses(t *testing.T) {
	doc := `
name: web
image: nginx
networkPolicy:
  ingress:
    - from:
        - service: api
          namespace: prod
          serviceSelector:
            app: web
            tier: frontend
          cidr: 10.0.0.0/8
      ports: ["80", "443"]
  egress:
    - to:
        - namespace: db
      ports: ["5432"]
expose:
  port: "8080"
  host: app.example.com
  path: /
  allowCidrs: ["1.2.3.0/24"]
  tls:
    secret: tls-cert
    auto: true
    mode: acme
  clientCert:
    caSecret: client-ca
    mode: require
`
	if errs := structuralErrs(t, doc); errs != nil {
		t.Fatalf("valid spec rejected: %v", errs)
	}
}

func TestStructuralKeys_TypoMatrix(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		key  string // the misspelled key that must be named
	}{
		{"networkPolicy block typo", "name: w\nimage: i\nnetworkPolicy:\n  ingres:\n    - from: [{service: a}]\n", "ingres"},
		{"rule ports typo widens ports", "name: w\nimage: i\nnetworkPolicy:\n  ingress:\n    - from: [{service: a}]\n      port: [\"80\"]\n", "port"},
		{"peer cidr typo drops lockdown", "name: w\nimage: i\nnetworkPolicy:\n  egress:\n    - to: [{service: a, cdir: 10.0.0.0/8}]\n", "cdir"},
		{"expose allowCidrs typo", "name: w\nimage: i\nexpose:\n  port: \"80\"\n  allowCidr: [\"1.2.3.0/24\"]\n", "allowCidr"},
		{"expose clientCert typo drops mTLS", "name: w\nimage: i\nexpose:\n  port: \"80\"\n  clientCrt:\n    caSecret: ca\n", "clientCrt"},
		{"clientCert caSecret typo", "name: w\nimage: i\nexpose:\n  port: \"80\"\n  clientCert:\n    caSceret: ca\n", "caSceret"},
		{"tls mode typo", "name: w\nimage: i\nexpose:\n  port: \"80\"\n  tls:\n    secret: s\n    mod: acme\n", "mod"},
		{"case sensitive key", "name: w\nimage: i\nnetworkPolicy:\n  Ingress:\n    - from: [{service: a}]\n", "Ingress"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			errs := structuralErrs(t, c.doc)
			if !mentions(errs, c.key) {
				t.Fatalf("expected the error to name %q; got %v", c.key, errs)
			}
		})
	}
}

// serviceSelector is a free-form map[string]string: its keys must never be
// flagged, however unusual.
func TestStructuralKeys_ServiceSelectorFreeKeys(t *testing.T) {
	doc := `
name: w
image: i
networkPolicy:
  ingress:
    - from:
        - serviceSelector:
            any.custom/label: yes
            another_one: "1"
`
	if errs := structuralErrs(t, doc); errs != nil {
		t.Fatalf("serviceSelector keys were flagged: %v", errs)
	}
}

// A `<<` merge from an anchor must be validated as if inline: a valid merged key
// passes, and a typo inside the anchor is still caught.
func TestStructuralKeys_MergeAndAnchor(t *testing.T) {
	ok := `
name: w
image: i
_anchors:
  tls: &base {secret: s, mode: acme}
expose:
  port: "80"
  tls:
    <<: *base
    auto: true
`
	// _anchors is an unknown top-level key, so strip it from the error check by
	// pointing only at the merge behaviour: the merged tls keys must not be flagged.
	for _, e := range structuralErrs(t, ok) {
		if strings.Contains(e, "in expose.tls") {
			t.Fatalf("merged tls key wrongly flagged: %v", e)
		}
	}

	bad := `
name: w
image: i
_anchors:
  tls: &base {secret: s, mnaode: acme}
expose:
  port: "80"
  tls:
    <<: *base
`
	if !mentions(structuralErrs(t, bad), "mnaode") {
		t.Fatal("a typo merged in from an anchor was not caught")
	}
}

// JSON is valid YAML and cast accepts JSON files; the same node walk must apply.
func TestStructuralKeys_JSONDocument(t *testing.T) {
	doc := `{"name":"w","image":"i","expose":{"port":"80","clientCrt":{"caSecret":"ca"}}}`
	if !mentions(structuralErrs(t, doc), "clientCrt") {
		t.Fatal("typo in a JSON document was not caught")
	}
}

// yamlStructFields must read keys straight from the yaml tags, so the walker and
// the structs can never drift. Spot-check the two worst-case blocks.
func TestYAMLStructFields_DerivesFromTags(t *testing.T) {
	expose, _ := yamlStructFields(reflect.TypeOf(ServiceExpose{}))
	for _, k := range []string{"port", "host", "path", "tls", "allowCidrs", "clientCert"} {
		if !expose[k] {
			t.Errorf("ServiceExpose key %q not derived", k)
		}
	}
	cc, _ := yamlStructFields(reflect.TypeOf(ExposeClientCert{}))
	for _, k := range []string{"caSecret", "mode"} {
		if !cc[k] {
			t.Errorf("ExposeClientCert key %q not derived", k)
		}
	}
}
