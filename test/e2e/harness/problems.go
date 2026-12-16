//go:build e2e
// +build e2e

package harness

import (
	"encoding/json"
	"fmt"
	"strings"
)

const maxProblems = 100

// problemsIn lists the warnings and errors in a runed log, in the order they
// first appeared. Repeats are counted on the first one's line, so an error
// that recurs every few seconds can't push the others out.
func problemsIn(log string) string {
	type problem struct {
		at    string
		count int
	}
	seen := map[string]*problem{}
	var order []string
	for _, entry := range logEntries(log) {
		level, _ := entry["level"].(string)
		if level != "WARN" && level != "ERROR" && level != "FATAL" {
			continue
		}
		at, _ := entry["timestamp"].(string)
		delete(entry, "timestamp")
		text, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		key := string(text)
		if p := seen[key]; p != nil {
			p.count++
			continue
		}
		seen[key] = &problem{at: at, count: 1}
		order = append(order, key)
	}

	var b strings.Builder
	for i, key := range order {
		if i == maxProblems {
			fmt.Fprintf(&b, "… and %d more\n", len(order)-maxProblems)
			break
		}
		p := seen[key]
		fmt.Fprintf(&b, "%s %s", p.at, key)
		if p.count > 1 {
			fmt.Fprintf(&b, " (%d times)", p.count)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// logEntries decodes the JSON entries in a log. runed writes them without
// newlines, and other output can sit between them, so this can't go by line.
func logEntries(log string) []map[string]any {
	var entries []map[string]any
	for {
		start := strings.IndexByte(log, '{')
		if start < 0 {
			return entries
		}
		log = log[start:]
		dec := json.NewDecoder(strings.NewReader(log))
		var entry map[string]any
		if err := dec.Decode(&entry); err != nil {
			log = log[1:]
			continue
		}
		entries = append(entries, entry)
		log = log[dec.InputOffset():]
	}
}
