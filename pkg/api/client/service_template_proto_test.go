package client

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

// templateFieldsNotOnAPI are the fields that replace instances when they
// change, but that the service API loses. Clients may not set a process.
var templateFieldsNotOnAPI = []string{"Process.", "Resources.GPU.", "InitSteps[].Resources.GPU."}

// A client compares template hashes to tell whether a cast replaces running
// instances, so every field that the hash reads has to survive the service API.
func TestServiceProto_CarriesTheTemplate(t *testing.T) {
	lost, carried := map[string]bool{}, map[string]bool{}
	for _, probe := range []string{"http", "tcp", "exec"} { // each uses other fields
		filled, leaves := &types.Service{}, map[string]string{}
		fillService(t, reflect.ValueOf(filled).Elem(), "", "", probe, leaves)
		got, err := ProtoToService(ServiceToProto(filled))
		require.NoError(t, err)
		back := map[string]string{}
		readLeaves(reflect.ValueOf(got).Elem(), "", back)

		for path, value := range leaves {
			changed := &types.Service{}
			fillService(t, reflect.ValueOf(changed).Elem(), "", path, probe, map[string]string{})
			if changed.CalculateTemplateHash() == filled.CalculateTemplateHash() {
				continue
			}
			if back[path] == value {
				carried[path] = true
			} else {
				lost[path] = true
			}
		}
	}
	require.Greater(t, len(carried), 50, "the walk doesn't reach the template")

	known := map[string]bool{}
	for path := range lost {
		i := slices.IndexFunc(templateFieldsNotOnAPI, func(prefix string) bool { return strings.HasPrefix(path, prefix) })
		if i >= 0 {
			known[templateFieldsNotOnAPI[i]] = true
		} else {
			assert.True(t, carried[path], "the service API loses %s, so a cast misjudges whether it replaces instances", path)
		}
	}
	assert.Len(t, known, len(templateFieldsNotOnAPI), "the API carries some of templateFieldsNotOnAPI now; take them out")
}

// fillService sets every value in v, with probes of the given type, and a
// different value at the path change. It records the values in leaves.
func fillService(t *testing.T, v reflect.Value, path, change, probe string, leaves map[string]string) {
	t.Helper()
	if v.Type() == reflect.TypeOf(time.Time{}) {
		v.Set(reflect.ValueOf(time.Unix(1, 0).UTC()))
		return
	}
	switch v.Kind() {
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		fillService(t, v.Elem(), path, change, probe, leaves)
		return
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Type().Field(i); f.IsExported() && !f.Anonymous {
				fillService(t, v.Field(i), strings.TrimPrefix(path+"."+f.Name, "."), change, probe, leaves)
			}
		}
		return
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillService(t, v.Index(0), path+"[]", change, probe, leaves)
		return
	case reflect.Map:
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		key.SetString("key")
		fillService(t, elem, path+"{}", change, probe, leaves)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, elem)
		return
	}
	other := path == change
	switch v.Kind() {
	case reflect.String:
		v.SetString(map[bool]string{false: "a", true: "b"}[other])
		if !other && strings.HasPrefix(path, "Health.") && strings.HasSuffix(path, ".Type") {
			v.SetString(probe)
		}
	case reflect.Bool:
		v.SetBool(!other)
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(map[bool]int64{false: 2, true: 3}[other])
	case reflect.Uint8, reflect.Uint32, reflect.Uint64:
		v.SetUint(map[bool]uint64{false: 2, true: 3}[other])
	case reflect.Float64:
		v.SetFloat(map[bool]float64{false: 2, true: 3}[other])
	default:
		t.Fatalf("%s: can't fill a %s", path, v.Kind())
	}
	leaves[path] = fmt.Sprint(v.Interface())
}

func readLeaves(v reflect.Value, path string, leaves map[string]string) {
	switch v.Kind() {
	case reflect.Ptr:
		if !v.IsNil() {
			readLeaves(v.Elem(), path, leaves)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Type().Field(i); f.IsExported() && !f.Anonymous {
				readLeaves(v.Field(i), strings.TrimPrefix(path+"."+f.Name, "."), leaves)
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			readLeaves(v.Index(i), path+"[]", leaves)
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			readLeaves(v.MapIndex(key), path+"{}", leaves)
		}
	default:
		leaves[path] = fmt.Sprint(v.Interface())
	}
}
