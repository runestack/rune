package utils

import (
	"cmp"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/runestack/rune/pkg/types"
)

const (
	// Not a word, as the reason for a failure is derived from words in the message.
	hiddenValue = "***"
	// Shorter values, like "root" or "docker", are often ordinary words of the
	// message, and a gap in a known sentence says what stood there. So they are
	// only hidden after a "=" and in double quotes, and so is a longer one that
	// is a phrase the reason is derived from, like "unauthorized".
	minHiddenAnywhere = 8
)

// hiddenValueError still unwraps to the original, for errors.Is.
type hiddenValueError struct {
	msg string
	err error
}

func (e *hiddenValueError) Error() string { return e.msg }
func (e *hiddenValueError) Unwrap() error { return e.err }

// HideValues replaces secret values in the message of err. A value that is also
// in the JSON visible, which the reader of the message can see anyway, is left
// alone: a gap there would only tell that the secret is the same.
//
// Call it before the message is shortened, as part of a value isn't recognized,
// and neither is its base64 form.
func HideValues(err error, values []string, visible string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, v := range hiddenForms(values, visible) {
		if HiddenAnywhere(v) {
			msg = strings.ReplaceAll(msg, v, hiddenValue)
			continue
		}
		asValue := regexp.MustCompile(`(["=])` + regexp.QuoteMeta(v) + `(\W|$)`)
		for range 2 { // in "A=x=x" the first match takes the second "="
			msg = asValue.ReplaceAllString(msg, "${1}"+hiddenValue+"${2}")
		}
	}
	if msg == err.Error() {
		return err
	}
	return &hiddenValueError{msg: msg, err: err}
}

// HiddenAnywhere reports whether HideValues replaces value wherever it stands,
// rather than only after a "=" and in double quotes.
func HiddenAnywhere(value string) bool {
	value = strings.TrimSpace(value)
	return len(value) >= minHiddenAnywhere && !types.InReasonPhrase(value)
}

// hiddenForms returns the ways a message may write each value or a part of it,
// the longest first, as one can be a part of another.
func hiddenForms(values []string, visible string) []string {
	var forms []string
	for _, value := range values {
		for _, text := range append(partsOf(value), strings.TrimSpace(value)) {
			quoted := strconv.Quote(text)
			asJSON, _ := json.Marshal(text) // also writes "&", "<" and ">" as \u0026 and so on
			inJSON := string(asJSON[1 : len(asJSON)-1])
			if strings.Contains(visible, inJSON) { // also true if it's empty
				continue
			}
			forms = append(forms, text, quoted[1:len(quoted)-1], inJSON, url.QueryEscape(text), url.PathEscape(text))
		}
	}
	slices.SortFunc(forms, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return slices.Compact(forms)
}

// partsOf returns what a message may repeat on its own of a key file: its lines
// and, if it's JSON, the strings in it. Short ones are often ordinary words.
func partsOf(value string) []string {
	var parts []string
	add := func(text string) {
		for line := range strings.Lines(text) {
			if line = strings.TrimSpace(line); len(line) >= minHiddenAnywhere {
				parts = append(parts, line)
			}
		}
	}
	add(value)
	var decoded any
	if json.Unmarshal([]byte(value), &decoded) == nil {
		eachString(decoded, add)
	}
	return parts
}

func eachString(decoded any, visit func(string)) {
	switch v := decoded.(type) {
	case string:
		visit(v)
	case []any:
		for _, e := range v {
			eachString(e, visit)
		}
	case map[string]any:
		for _, e := range v {
			eachString(e, visit)
		}
	}
}
