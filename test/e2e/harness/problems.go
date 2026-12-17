//go:build e2e
// +build e2e

package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

const maxProblems = 100

// problemsIn lists the warnings and errors in a runed log, in the order they
// first appeared. Repeats are counted on the first one's line, so an error
// that recurs every few seconds can't push the others out.
func problemsIn(log string) string {
	type problem struct {
		text  string
		count int
	}
	seen := map[string]*problem{}
	var order []*problem
	eachLogEntry(log, func(entry map[string]any) {
		switch entry["level"] {
		case "WARN", "ERROR", "FATAL":
		default:
			return
		}
		at, _ := entry["timestamp"].(string)
		delete(entry, "timestamp")
		text, err := json.Marshal(entry)
		if err != nil {
			return
		}
		// Durations and counters differ between repeats of the same problem.
		maps.DeleteFunc(entry, func(_ string, v any) bool {
			_, number := v.(json.Number)
			return number
		})
		key, err := json.Marshal(entry)
		if err != nil {
			return
		}
		if p := seen[string(key)]; p != nil {
			p.count++
			return
		}
		p := &problem{text: at + " " + string(text), count: 1}
		seen[string(key)] = p
		order = append(order, p)
	})

	var b strings.Builder
	for i, p := range order {
		if i == maxProblems {
			fmt.Fprintf(&b, "… and %d more\n", len(order)-maxProblems)
			break
		}
		b.WriteString(p.text)
		if p.count > 1 {
			fmt.Fprintf(&b, " (%d times)", p.count)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// eachLogEntry calls f with each JSON entry in a log. runed writes them without
// newlines, and other output can sit between them, so this can't go by line.
func eachLogEntry(log string, f func(map[string]any)) {
	for {
		start := strings.IndexByte(log, '{')
		if start < 0 {
			return
		}
		log = log[start:]
		dec := json.NewDecoder(strings.NewReader(log))
		dec.UseNumber()
		var entry map[string]any
		if err := dec.Decode(&entry); err != nil {
			log = log[1:]
			continue
		}
		f(entry)
		log = log[dec.InputOffset():]
	}
}
