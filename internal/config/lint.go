package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	tomlv2 "github.com/pelletier/go-toml/v2"
	"github.com/runestack/rune/pkg/log"
	"gopkg.in/yaml.v3"
)

// Finding is one problem `rune lint` reports for a runefile. Line is 0 when
// it is unknown, which is always the case for TOML.
type Finding struct {
	Line    int
	Message string
}

// LintFile checks a runefile the way runed reads it: the same decoder, the
// same notion of an unknown key, and the values runed would reject or
// silently replace. data is the file's contents, used for line numbers.
func LintFile(path string, data []byte) []Finding {
	lines := keyLines(path, data)
	cfg, unknown, err := LoadWithUnknownKeys(path)
	if err != nil {
		line := 0
		if m := decodeErrKey.FindStringSubmatch(err.Error()); m != nil {
			line = lines(m[1])
		}
		return []Finding{{Line: line, Message: err.Error()}}
	}
	var out []Finding
	for _, k := range unknown {
		out = append(out, Finding{Line: lines(k), Message: fmt.Sprintf("unknown key '%s': runed ignores it", k)})
	}
	for _, e := range cfg.Validate() {
		out = append(out, Finding{Line: lines(e.Key), Message: e.Key + ": " + e.Message})
	}
	return out
}

// ValidationError is a runefile value runed mishandles at startup.
type ValidationError struct {
	Key     string
	Message string
}

func (e ValidationError) Error() string { return e.Key + ": " + e.Message }

// Validate reports values runed does not do what the operator meant with:
// it fails on them later, falls back to a default, or listens on a random
// port.
func (c *Config) Validate() []ValidationError {
	var errs []ValidationError
	if c.Server.GRPCAddr == "" && c.Server.HTTPAddr == "" {
		errs = append(errs, ValidationError{"server", "at least one of grpc_address or http_address must be set"})
	}
	if c.Docker.NegotiationTimeoutSeconds < 0 {
		errs = append(errs, ValidationError{"docker.negotiation_timeout_seconds", "cannot be negative"})
	}
	// runed prints a warning and falls back to info / text.
	if _, err := log.ParseLevel(c.Log.Level); err != nil {
		errs = append(errs, ValidationError{"log.level", "must be one of debug, info, warn, error, fatal"})
	}
	switch strings.ToLower(c.Log.Format) {
	case "json", "text", "pretty":
	default:
		errs = append(errs, ValidationError{"log.format", "must be one of json, text, pretty"})
	}
	if c.Secret.Encryption.Enabled {
		switch c.Secret.Encryption.KEK.Source {
		case "file", "env", "generated":
		default:
			errs = append(errs, ValidationError{"secret.encryption.kek.source", "must be one of file, env, generated"})
		}
	}
	if err := c.ValidateKEK(); err != nil {
		errs = append(errs, ValidationError{"secret.encryption.kek.passphrase.enabled", err.Error()})
	}
	return errs
}

// castfileKeys are the top-level keys of a castfile. "secret" is also a
// runefile section, so it alone does not make a file a runefile.
var castfileKeys = map[string]bool{
	"service": true, "services": true, "secret": true, "secrets": true,
	"configmap": true, "configmaps": true, "storageclass": true,
	"storageclasses": true, "volume": true, "volumes": true,
}

// IsRunefile reports whether a file is a runefile rather than a castfile: it
// is named runefile.{toml,yaml,yml}, or it has no key only a castfile has and
// its runefile-only sections are either all of its keys or at least two. The
// last rule keeps another tool's config (say a Spring application.yaml with
// `server:`) out, while a runefile with one misspelled section is still
// linted. The error is a syntax error, so lint can report it with its line.
func IsRunefile(path string, data []byte) (bool, error) {
	base := strings.ToLower(filepath.Base(path))
	switch base {
	case "runefile.toml", "runefile.yaml", "runefile.yml":
		return true, nil
	}
	keys, err := topLevelKeys(path, data)
	if err != nil {
		return false, err
	}
	sections := runefileSections()
	matched := 0
	for _, k := range keys {
		switch {
		case castfileKeys[k] && !sections[k]:
			return false, nil
		case sections[k] && !castfileKeys[k]:
			matched++
		}
	}
	return matched > 0 && (matched == len(keys) || matched >= 2), nil
}

// legacySections were runefile sections nothing read, since removed from
// Config. They still count for detection, so an older runefile is recognised
// and its dead keys reported rather than it being linted as a castfile.
var legacySections = []string{"client", "namespace", "plugins", "resources"}

// runefileSections is every top-level runefile key: Config's own sections,
// the top-level keys read outside it, and the legacy sections.
func runefileSections() map[string]bool {
	s := map[string]bool{}
	for _, k := range legacySections {
		s[k] = true
	}
	t := reflect.TypeOf(Config{})
	for i := 0; i < t.NumField(); i++ {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
			s[name] = true
		}
	}
	for k := range readElsewhere {
		if !strings.Contains(k, ".") {
			s[k] = true
		}
	}
	return s
}

func isTOML(path string) bool { return strings.EqualFold(filepath.Ext(path), ".toml") }

// topLevelKeys reads YAML through the node tree because castfiles repeat
// top-level keys and carry template syntax, which a map decode rejects.
func topLevelKeys(path string, data []byte) ([]string, error) {
	var keys []string
	if isTOML(path) {
		var m map[string]any
		if err := tomlv2.Unmarshal(data, &m); err != nil {
			return nil, err
		}
		for k := range m {
			keys = append(keys, k)
		}
		return keys, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil
	}
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		keys = append(keys, root.Content[i].Value)
	}
	return keys, nil
}

// decodeErrKey picks the key path out of a decode error such as
// "'secret.encryption' expected a map or struct, got ...".
var decodeErrKey = regexp.MustCompile(`'([^']+)' expected`)

var pathSegment = regexp.MustCompile(`([^.\[\]]+)|\[(\d+)\]`)

// keyLines returns a lookup from a dotted key path, such as
// docker.registries[0].auth.token, to its line in a YAML runefile. Viper
// lowercases keys, so the match ignores case. TOML has no line information
// here, so every lookup returns 0.
func keyLines(path string, data []byte) func(string) int {
	var doc yaml.Node
	if isTOML(path) || yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 {
		return func(string) int { return 0 }
	}
	return func(key string) int { return lineOf(doc.Content[0], key) }
}

// lineOf walks key's segments from node and returns the line of the deepest
// mapping key it reaches.
func lineOf(node *yaml.Node, key string) int {
	line := 0
	for _, m := range pathSegment.FindAllStringSubmatch(key, -1) {
		var next *yaml.Node
		switch {
		case m[2] != "" && node.Kind == yaml.SequenceNode:
			if i, _ := strconv.Atoi(m[2]); i < len(node.Content) {
				next = node.Content[i]
			}
		case m[1] != "" && node.Kind == yaml.MappingNode:
			var k *yaml.Node
			k, next = mappingEntry(node, m[1])
			if k != nil {
				line = k.Line
			}
		}
		if next == nil {
			return line
		}
		node = next
	}
	return line
}

// mappingEntry finds name in a mapping node, ignoring case because viper
// lowercases keys.
func mappingEntry(node *yaml.Node, name string) (*yaml.Node, *yaml.Node) {
	for j := 0; j+1 < len(node.Content); j += 2 {
		if strings.EqualFold(node.Content[j].Value, name) {
			return node.Content[j], node.Content[j+1]
		}
	}
	return nil, nil
}
