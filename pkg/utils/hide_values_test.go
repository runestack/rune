package utils

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHideValues(t *testing.T) {
	const keyFile = `{"token_uri": "https://a.example/token", "zone": "ams3", "keys": [{"k": "hunter2&<x>"}]}`
	for name, tc := range map[string]struct {
		msg, want string
		values    []string
	}{
		"plain":                    {"bad hunter2-value here", "bad *** here", []string{"hunter2-value"}},
		"longest first":            {"hunter2-ref-and-more, hunter2-ref", "***, ***", []string{"hunter2-ref", "hunter2-ref-and-more"}},
		"8 characters":             {"at 12345678 now", "at *** now", []string{"12345678"}},
		"7 characters":             {"at 1234567 now", "at 1234567 now", []string{"1234567"}},
		"short, as a value":        {`PW=4829 and "4829"`, `PW=*** and "***"`, []string{"4829"}},
		"short, twice":             {"A=x1=x1=x1 B=x1", "A=***=***=*** B=***", []string{"x1"}},
		"word of the login hint":   {"403 Forbidden", "403 Forbidden", []string{"Forbidden"}},
		"short, in a word":         {"PW=dockerd", "PW=dockerd", []string{"docker"}},
		"short, special character": {"PW=a.b PW=axb", "PW=*** PW=axb", []string{"a.b"}},
		"newline at the end":       {"PW=hunter2-value.", "PW=***.", []string{"hunter2-value\n"}},
		"lines":                    {`one hunter2-a, all hunter2-a\nhunter2-b`, "one ***, all ***", []string{"hunter2-a\nhunter2-b\n"}},
		"short line":               {"at line root", "at line root", []string{"root\nhunter2-b"}},
		"in JSON":                  {`sent {"t":"hunter2\u0026\u003cval\u003e"}`, `sent {"t":"***"}`, []string{"hunter2&<val>"}},
		"unescaped, same value":    {"sent hunter2&<val>", "sent ***", []string{"hunter2&<val>"}},
		"in a URL's query":         {"GET /?t=hunter2%2Fval%2B: 401", "GET /?t=***: 401", []string{"hunter2/val+"}},
		"in a URL's path":          {"GET /hunter2%20val: 404", "GET /***: 404", []string{"hunter2 val"}},
		"a string in JSON":         {`Post "https://a.example/token": EOF`, `Post "***": EOF`, []string{keyFile}},
		"a nested one, in JSON":    {`k is hunter2\u0026\u003cx\u003e`, "k is ***", []string{keyFile}},
		"a short string in JSON":   {`zone "ams3" is full`, `zone "ams3" is full`, []string{keyFile}},
		"a field's name in JSON":   {"token_uri is missing", "token_uri is missing", []string{keyFile}},
		"empty":                    {"PW= is \"\"", "PW= is \"\"", []string{"", " ", "\n"}},
		"visible":                  {"image postgres:16", "image postgres:16", []string{"postgres:16"}},
		"visible, escaped there":   {`a<b>&c, a\u003cb\u003e\u0026c, a%3Cb%3E%26c`, `a<b>&c, a\u003cb\u003e\u0026c, a%3Cb%3E%26c`, []string{"a<b>&c"}},
		"short line, after a =":    {"A=root", "A=root", []string{"root\nhunter2-b"}},
		"word of the reason":       {`cannot schedule PW=schedule`, `cannot schedule PW=***`, []string{"schedule"}},
		"has a word of the reason": {"bad probe-hunter2", "bad ***", []string{"probe-hunter2"}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.EqualError(t, HideValues(errors.New(tc.msg), tc.values, `{"image":"postgres:16","command":"a\u003cb\u003e\u0026c"}`), tc.want)
		})
	}
}

func TestHideValues_KeepsTheError(t *testing.T) {
	assert.NoError(t, HideValues(nil, []string{"hunter2-value"}, ""))

	err := fmt.Errorf("open hunter2-value: %w", fs.ErrNotExist)
	hidden := HideValues(err, []string{"hunter2-value"}, "")
	assert.EqualError(t, hidden, "open ***: file does not exist")
	assert.ErrorIs(t, hidden, fs.ErrNotExist)
	assert.Same(t, err, HideValues(err, []string{"something-else"}, ""), "an unchanged error isn't wrapped")
}
