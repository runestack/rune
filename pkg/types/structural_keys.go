package types

import (
	"fmt"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// collectNetworkPolicyKeyErrors records every unknown key inside a service's
// networkPolicy block. A misspelled key there is dropped by the typed decode
// and silently widens access (a bad `ingress:` removes the whole ruleset, a
// bad `ports:` on a rule stops restricting ports), so it must be refused.
func collectNetworkPolicyKeyErrors(node *yaml.Node, errs *[]string) {
	checkYAMLKeysAgainstType(node, reflect.TypeOf(ServiceNetworkPolicy{}), "networkPolicy", errs)
}

// collectExposeKeyErrors records every unknown key inside a service's expose
// block, including its tls and clientCert sub-blocks — a misspelled
// `clientCert`/`allowCidrs` key drops an origin-lockdown control without a word.
func collectExposeKeyErrors(node *yaml.Node, errs *[]string) {
	checkYAMLKeysAgainstType(node, reflect.TypeOf(ServiceExpose{}), "expose", errs)
}

// checkYAMLKeysAgainstType walks a decoded YAML node against the Go type it
// unmarshals into and appends an error for every mapping key the type does not
// define. Allowed keys are read from the struct's yaml tags, so a field added
// to the type is covered automatically and no hand-maintained list can fall out
// of sync with it. Free-form map fields (e.g. serviceSelector) take any key and
// are not descended into; merge keys (<<) and aliases are resolved so a key
// merged in from an anchor is validated as if written inline.
func checkYAMLKeysAgainstType(node *yaml.Node, t reflect.Type, path string, errs *[]string) {
	node = resolveYAMLAlias(node)
	if node == nil {
		return
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	switch node.Kind {
	case yaml.MappingNode:
		checkMappingKeys(node, t, path, errs)
	case yaml.SequenceNode:
		if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			for _, item := range node.Content {
				checkYAMLKeysAgainstType(item, t.Elem(), path, errs)
			}
		}
	}
}

func checkMappingKeys(node *yaml.Node, t reflect.Type, path string, errs *[]string) {
	switch t.Kind() {
	case reflect.Struct:
		checkStructMapping(node, t, path, errs)
	case reflect.Map:
		// Free-form map: any key is valid. Descend into values only when the value
		// type is itself structured (serviceSelector is map[string]string, so this
		// stops there).
		if yamlStructured(t.Elem()) {
			for i := 1; i < len(node.Content); i += 2 {
				checkYAMLKeysAgainstType(node.Content[i], t.Elem(), path, errs)
			}
		}
	}
}

func checkStructMapping(node *yaml.Node, t reflect.Type, path string, errs *[]string) {
	allowed, fieldType := yamlStructFields(t)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, val := node.Content[i], node.Content[i+1]
		if key.Value == "<<" { // merge key: validate what it merges in, inline
			for _, m := range yamlMergeSources(val) {
				checkYAMLKeysAgainstType(m, t, path, errs)
			}
			continue
		}
		if !allowed[key.Value] {
			*errs = append(*errs, fmt.Sprintf("unknown field '%s' in %s at line %d", key.Value, path, key.Line))
			continue
		}
		checkYAMLKeysAgainstType(val, fieldType[key.Value], path+"."+key.Value, errs)
	}
}

// resolveYAMLAlias follows an alias node to the anchored node it stands for.
func resolveYAMLAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// yamlStructFields returns the yaml keys a struct accepts and each key's field
// type, following inline-embedded structs so their keys count at this level.
func yamlStructFields(t reflect.Type) (map[string]bool, map[string]reflect.Type) {
	allowed := make(map[string]bool)
	ftype := make(map[string]reflect.Type)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		parts := strings.Split(f.Tag.Get("yaml"), ",")
		if hasYAMLOption(parts[1:], "inline") {
			addInlineFields(f.Type, allowed, ftype)
			continue
		}
		if name := parts[0]; name != "" && name != "-" {
			allowed[name] = true
			ftype[name] = f.Type
		}
	}
	return allowed, ftype
}

func hasYAMLOption(opts []string, want string) bool {
	for _, o := range opts {
		if o == want {
			return true
		}
	}
	return false
}

// addInlineFields folds an inline-embedded struct's keys in at the parent level.
func addInlineFields(ft reflect.Type, allowed map[string]bool, ftype map[string]reflect.Type) {
	for ft.Kind() == reflect.Ptr {
		ft = ft.Elem()
	}
	if ft.Kind() != reflect.Struct {
		return
	}
	ea, ef := yamlStructFields(ft)
	for k := range ea {
		allowed[k] = true
		ftype[k] = ef[k]
	}
}

// yamlStructured reports whether a type (through pointers, slices and maps)
// bottoms out in a struct — i.e. whether its keys are worth checking.
func yamlStructured(t reflect.Type) bool {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		return true
	case reflect.Slice, reflect.Array, reflect.Map:
		return yamlStructured(t.Elem())
	default:
		return false
	}
}

// yamlMergeSources returns the mapping nodes a `<<` value merges in, following
// aliases. The value is either one alias/mapping or a sequence of them.
func yamlMergeSources(v *yaml.Node) []*yaml.Node {
	v = resolveYAMLAlias(v)
	if v == nil {
		return nil
	}
	switch v.Kind {
	case yaml.SequenceNode:
		var out []*yaml.Node
		for _, item := range v.Content {
			if m := resolveYAMLAlias(item); m != nil && m.Kind == yaml.MappingNode {
				out = append(out, m)
			}
		}
		return out
	case yaml.MappingNode:
		return []*yaml.Node{v}
	default:
		return nil
	}
}
