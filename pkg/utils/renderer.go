package utils

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	yaml "gopkg.in/yaml.v3"
)

// Renderer provides cached, guarded rendering of runeset placeholders.
type Renderer struct {
	Root          string
	Values        map[string]interface{}
	Ctx           map[string]interface{}
	FileCache     map[string]string
	TemplateCache map[string]string
	Stack         []string // include stack for cycle detection (absolute paths)
	MaxDepth      int
	written       int // bytes so far, see spend
	PhRegex       *regexp.Regexp
	Filters       map[string]func(current interface{}, args []interface{}, ok bool) (interface{}, bool, error)
}

// NewRenderer creates a renderer with sane defaults.
func NewRenderer(root string, values map[string]interface{}, ctx map[string]interface{}) *Renderer {
	r := &Renderer{
		Root:          root,
		Values:        values,
		Ctx:           ctx,
		FileCache:     make(map[string]string),
		TemplateCache: make(map[string]string),
		Stack:         nil,
		MaxDepth:      32,
		PhRegex:       regexp.MustCompile(`\{\{(.*?)\}\}`),
		Filters:       make(map[string]func(interface{}, []interface{}, bool) (interface{}, bool, error)),
	}
	// Built-in default filter
	r.Filters["default"] = func(current interface{}, args []interface{}, ok bool) (interface{}, bool, error) {
		if len(args) != 1 {
			return nil, false, fmt.Errorf("default requires exactly one argument")
		}
		if !ok || current == nil {
			return args[0], true, nil
		}
		return current, ok, nil
	}
	return r
}

// HasPlaceholders reports whether a string contains template delimiters.
func HasPlaceholders(s string) bool {
	return strings.Contains(s, "{{") && strings.Contains(s, "}}")
}

// RenderValuesMapFixpoint repeatedly renders placeholders in the map until a fixpoint
// is reached or maxPasses is exceeded.
func (r *Renderer) RenderValuesMapFixpoint(values map[string]interface{}, maxPasses int) error {
	before, err := r.marshal(values)
	if err != nil {
		return err
	}
	for i := 0; i < maxPasses; i++ {
		if err := r.RenderValuesMap(values); err != nil {
			return err
		}
		after, err := r.marshal(values)
		if err != nil {
			return err
		}
		if bytes.Equal(before, after) {
			break
		}
		before = after
	}
	return nil
}

// PreprocessValuesYAML pre-processes values YAML text to support unquoted placeholders
// by quoting bare placeholders and then rendering placeholders against the renderer state.
func (r *Renderer) PreprocessValuesYAML(text string) (string, error) {
	quoted := PreQuoteUnquotedPlaceholders(text)
	if HasPlaceholders(quoted) {
		return r.RenderString(quoted, 0)
	}
	return quoted, nil
}

// PreQuoteUnquotedPlaceholders wraps bare {{ ... }} placeholders where a value
// consists solely of a placeholder (key: {{...}} or - {{...}}) to avoid YAML parse errors.
func PreQuoteUnquotedPlaceholders(in string) string {
	lines := strings.Split(in, "\n")
	for i, line := range lines {
		trimLeft := strings.TrimLeft(line, " \t")
		indentLen := len(line) - len(trimLeft)
		indent := line[:indentLen]
		rest := trimLeft
		if rest == "" {
			continue
		}
		if strings.HasPrefix(rest, "- ") {
			val := strings.TrimSpace(rest[2:])
			if strings.HasPrefix(val, "{{") && strings.HasSuffix(val, "}}") && !(strings.HasPrefix(val, "\"") || strings.HasPrefix(val, "'")) {
				lines[i] = indent + "- \"" + val + "\""
				continue
			}
		}
		colonIdx := strings.Index(rest, ":")
		if colonIdx > 0 {
			after := strings.TrimSpace(rest[colonIdx+1:])
			if after != "" && strings.HasPrefix(after, "{{") && strings.HasSuffix(after, "}}") && !(strings.HasPrefix(after, "\"") || strings.HasPrefix(after, "'")) {
				before := rest[:colonIdx+1]
				lines[i] = indent + before + " \"" + after + "\""
				continue
			}
		}
	}
	return strings.Join(lines, "\n")
}

// RenderValuesMap walks a map and renders any string placeholders using this renderer.
// It mutates the provided map in place.
func (r *Renderer) RenderValuesMap(values map[string]interface{}) error {
	var walk func(any) (any, error)
	walk = func(n any) (any, error) {
		switch t := n.(type) {
		case map[string]interface{}:
			for k, v := range t {
				nv, err := walk(v)
				if err != nil {
					return nil, err
				}
				t[k] = nv
			}
			return t, nil
		case []interface{}:
			for i, v := range t {
				nv, err := walk(v)
				if err != nil {
					return nil, err
				}
				t[i] = nv
			}
			return t, nil
		case string:
			if strings.Contains(t, "{{") && strings.Contains(t, "}}") {
				out, err := r.RenderString(t, 0)
				if err != nil {
					return nil, err
				}
				return out, nil
			}
			return t, nil
		default:
			return t, nil
		}
	}
	_, err := walk(values)
	return err
}

// maxRendered limits the text a renderer reads and writes in all. Tests lower it.
var maxRendered = 64 << 20

// includeCost is what an include counts for, however little it gives. Files
// that include others several times multiply at each level.
const includeCost = 1024

// spend counts n bytes of text, read or written, and fails above maxRendered.
// Call it before building the text. Text counts again at each level of includes.
func (r *Renderer) spend(n int) error {
	if r.written += n; r.written > maxRendered {
		return fmt.Errorf("this renders to too much text (limit: %d bytes). Files that include others several times "+
			"multiply it, and so do YAML aliases", maxRendered)
	}
	return nil
}

// spendWriter counts what is written to it.
type spendWriter struct {
	r   *Renderer
	out bytes.Buffer
}

func (w *spendWriter) Write(p []byte) (int, error) {
	if err := w.r.spend(len(p)); err != nil {
		return 0, err
	}
	return w.out.Write(p)
}

// marshal is yaml.Marshal, which writes each alias in full, with a limit.
func (r *Renderer) marshal(v interface{}) ([]byte, error) {
	w := &spendWriter{r: r}
	enc := yaml.NewEncoder(w)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return w.out.Bytes(), nil
}

// indentLines splits text into lines that start with indent.
func (r *Renderer) indentLines(text, indent string) ([]string, error) {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if err := r.spend(len(indent) + len(line) + 1); err != nil {
			return nil, err
		}
		lines[i] = indent + line
	}
	return lines, nil
}

// RenderString renders a YAML text with recursion/depth guards and caching.
func (r *Renderer) RenderString(input string, depth int) (string, error) {
	if depth > r.MaxDepth {
		return "", fmt.Errorf("template recursion exceeded max depth %d", r.MaxDepth)
	}
	lines := strings.Split(input, "\n")
	var out []string
	for _, line := range lines {
		if err := r.spend(len(line) + 1); err != nil {
			return "", err
		}
		trim := strings.TrimSpace(line)
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		// Standalone inclusion for template: (full line)
		if strings.HasPrefix(trim, "{{") && strings.HasSuffix(trim, "}}") {
			inner := strings.TrimSpace(trim[2 : len(trim)-2])
			if strings.HasPrefix(inner, "template:") {
				path := strings.TrimSpace(strings.TrimPrefix(inner, "template:"))
				rendered, err := r.renderIncludeTemplate(path, indent, depth)
				if err != nil {
					return "", err
				}
				out = append(out, rendered...)
				continue
			}
		}
		// Process inline placeholders (values:/context:) and whole-node insertions including file:
		processed, err := r.processLine(line, indent, depth)
		if err != nil {
			return "", err
		}
		if processed == nil {
			// line consumed (e.g., file: whole-node)
			continue
		}
		if err := r.spend(len(*processed) + 1); err != nil {
			return "", err
		}
		out = append(out, *processed)
	}
	return strings.Join(out, "\n"), nil
}

func (r *Renderer) renderIncludeTemplate(path, indent string, depth int) ([]string, error) {
	rendered, err := r.renderFile(path, depth)
	if err != nil {
		return nil, fmt.Errorf("include template %s: %w", path, err)
	}
	out, err := r.indentLines(rendered, indent)
	if err != nil {
		return nil, fmt.Errorf("include template %s: %w", path, err)
	}
	for i, l := range out {
		if l == indent {
			out[i] = ""
		}
	}
	return out, nil
}

// placeholder AST (Design C)
type refType int

const (
	refValues refType = iota
	refContext
)

type filterNode struct {
	name string
	args []interface{}
}

type placeholderExpr struct {
	rt      refType
	path    string
	filters []filterNode
}

func (r *Renderer) parsePlaceholder(expr string) (*placeholderExpr, error) {
	// Split pipeline by unquoted |
	parts := splitPipeline(expr)
	if len(parts) == 0 {
		return nil, fmt.Errorf("empty placeholder")
	}
	head := strings.TrimSpace(parts[0])
	pe := &placeholderExpr{}
	switch {
	case strings.HasPrefix(head, "values:"):
		pe.rt = refValues
		pe.path = strings.TrimSpace(strings.TrimPrefix(head, "values:"))
	case strings.HasPrefix(head, "context:"):
		pe.rt = refContext
		pe.path = strings.TrimSpace(strings.TrimPrefix(head, "context:"))
	default:
		return nil, fmt.Errorf("unknown placeholder head: %s", head)
	}
	// Filters
	for i := 1; i < len(parts); i++ {
		seg := strings.TrimSpace(parts[i])
		if seg == "" {
			continue
		}
		name, argStr := splitFilter(seg)
		fn := filterNode{name: name}
		if argStr != "" {
			var arg interface{}
			if err := yaml.Unmarshal([]byte(argStr), &arg); err != nil {
				return nil, fmt.Errorf("invalid filter arg for %s: %w", name, err)
			}
			fn.args = []interface{}{arg}
		}
		pe.filters = append(pe.filters, fn)
	}
	return pe, nil
}

func splitPipeline(s string) []string {
	var parts []string
	cur := &strings.Builder{}
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			cur.WriteByte(ch)
			continue
		}
		if ch == '|' && !inSingle && !inDouble {
			parts = append(parts, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		parts = append(parts, strings.TrimSpace(cur.String()))
	}
	return parts
}

func splitFilter(seg string) (string, string) {
	// name[: arg]
	idx := strings.Index(seg, ":")
	if idx < 0 {
		return strings.TrimSpace(seg), ""
	}
	name := strings.TrimSpace(seg[:idx])
	arg := strings.TrimSpace(seg[idx+1:])
	return name, arg
}

func (r *Renderer) evalPlaceholder(pe *placeholderExpr) (interface{}, bool, error) {
	var src map[string]interface{}
	if pe.rt == refValues {
		src = r.Values
	} else {
		src = r.Ctx
	}
	val, ok := lookupRunesetValue(src, pe.path)
	// Apply filters left-to-right
	for _, f := range pe.filters {
		if r.Filters != nil {
			if fn, exists := r.Filters[f.name]; exists {
				nv, nok, err := fn(val, f.args, ok)
				if err != nil {
					return nil, false, err
				}
				val, ok = nv, nok
				continue
			}
		}
		if f.name == "default" {
			if len(f.args) != 1 {
				return nil, false, fmt.Errorf("default requires exactly one argument")
			}
			if !ok || val == nil {
				val = f.args[0]
				ok = true
			}
			continue
		}
		return nil, false, fmt.Errorf("unknown filter: %s", f.name)
	}
	return val, ok, nil
}

func (r *Renderer) processLine(line, indent string, depth int) (*string, error) {
	builder := &bytes.Buffer{}
	restOfLine := line
	for {
		loc := r.PhRegex.FindStringIndex(restOfLine)
		if loc == nil {
			builder.WriteString(restOfLine)
			break
		}
		before := restOfLine[:loc[0]]
		match := restOfLine[loc[0]:loc[1]]
		inner := strings.TrimSpace(match[2 : len(match)-2])
		rest := restOfLine[loc[1]:]
		// Whole-node insertions if key: {{...}} at end
		if strings.HasSuffix(before, ": ") && strings.TrimSpace(rest) == "" {
			// file:
			if strings.HasPrefix(inner, "file:") {
				path := strings.TrimSpace(strings.TrimPrefix(inner, "file:"))
				incPath := filepath.Join(r.Root, path)
				baseRoot, _ := filepath.Abs(r.Root)
				incAbs, _ := filepath.Abs(incPath)
				if !strings.HasPrefix(incAbs, baseRoot+string(os.PathSeparator)) {
					return nil, fmt.Errorf("file include escapes runeset root: %s", path)
				}
				if r.inStack(incAbs) {
					return nil, fmt.Errorf("file include cycle detected: %s", incAbs)
				}
				content, err := r.readCached(incAbs)
				if err != nil {
					return nil, fmt.Errorf("include file %s: %w", path, err)
				}
				r.push(incAbs)
				renderedInc, err := r.RenderString(content, depth+1)
				r.pop()
				if err != nil {
					return nil, err
				}
				outLines, err := r.indentLines(renderedInc, indent+"  ")
				if err != nil {
					return nil, fmt.Errorf("include file %s: %w", path, err)
				}
				joined := before + "|-\n" + strings.Join(outLines, "\n")
				return &joined, nil
			}
			// values:/context: whole-node with optional filters
			if strings.HasPrefix(inner, "values:") || strings.HasPrefix(inner, "context:") {
				exp, err := r.parsePlaceholder(inner)
				if err != nil {
					return nil, err
				}
				val, ok, err := r.evalPlaceholder(exp)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, fmt.Errorf("missing %s:%s", map[refType]string{refValues: "values", refContext: "context"}[exp.rt], exp.path)
				}
				switch v := val.(type) {
				case string:
					joined := before + v
					return &joined, nil
				case int, int32, int64, float32, float64, bool:
					joined := before + fmt.Sprintf("%v", v)
					return &joined, nil
				default:
					frag, err := r.marshalFragment(val, indent+"  ")
					if err != nil {
						return nil, err
					}
					lines := []string{strings.TrimRight(before, " ")}
					lines = append(lines, frag...)
					joined := strings.Join(lines, "\n")
					return &joined, nil
				}
			}
		}
		// Inline replacements (values:/context: with optional filters)
		if strings.HasPrefix(inner, "values:") || strings.HasPrefix(inner, "context:") {
			exp, err := r.parsePlaceholder(inner)
			if err != nil {
				return nil, err
			}
			val, ok, err := r.evalPlaceholder(exp)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("missing %s:%s", map[refType]string{refValues: "values", refContext: "context"}[exp.rt], exp.path)
			}
			switch val.(type) {
			case nil, string, bool, int, int64, float64:
			default:
				// Sprintf writes out every alias before the text can be counted.
				if _, err := r.marshal(val); err != nil {
					return nil, err
				}
			}
			text := fmt.Sprintf("%v", val)
			if err := r.spend(len(text)); err != nil {
				return nil, err
			}
			builder.WriteString(before)
			builder.WriteString(text)
			restOfLine = rest
			continue
		}
		// Unsupported placeholder in this loop; just emit literal and continue scanning after it
		builder.WriteString(before)
		builder.WriteString(match)
		restOfLine = rest
	}
	result := builder.String()
	if result == "" {
		return nil, nil
	}
	return &result, nil
}

func (r *Renderer) readCached(absPath string) (string, error) {
	if err := r.spend(includeCost); err != nil {
		return "", err
	}
	if v, ok := r.FileCache[absPath]; ok {
		return v, nil
	}
	b, err := os.ReadFile(absPath)
	if err != nil {
		return "", err
	}
	s := string(b)
	r.FileCache[absPath] = s
	return s, nil
}

func (r *Renderer) push(p string) { r.Stack = append(r.Stack, p) }
func (r *Renderer) pop() {
	if len(r.Stack) > 0 {
		r.Stack = r.Stack[:len(r.Stack)-1]
	}
}
func (r *Renderer) inStack(p string) bool {
	for _, s := range r.Stack {
		if s == p {
			return true
		}
	}
	return false
}

func lookupRunesetValue(values map[string]interface{}, path string) (interface{}, bool) {
	segs := strings.Split(path, ".")
	var cur any = values
	for _, s := range segs {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return nil, false
		}
		cur, ok = m[s]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func (r *Renderer) marshalFragment(v interface{}, indent string) ([]string, error) {
	b, err := r.marshal(v)
	if err != nil {
		return nil, err
	}
	return r.indentLines(strings.TrimRight(string(b), "\n"), indent)
}

// renderFile reads a file under root and returns its rendered contents.
func (r *Renderer) renderFile(relPath string, depth int) (string, error) {
	incPath := filepath.Join(r.Root, relPath)
	baseRoot, _ := filepath.Abs(r.Root)
	incAbs, _ := filepath.Abs(incPath)
	if !strings.HasPrefix(incAbs, baseRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("file include escapes runeset root: %s", relPath)
	}
	if r.inStack(incAbs) {
		return "", fmt.Errorf("file include cycle detected: %s", incAbs)
	}
	content, err := r.readCached(incAbs)
	if err != nil {
		return "", err
	}
	r.push(incAbs)
	out, err := r.RenderString(content, depth+1)
	r.pop()
	if err != nil {
		return "", err
	}
	return out, nil
}
