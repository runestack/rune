package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	yaml "gopkg.in/yaml.v3"
)

func runRunesetCast(root string, opts *castOptions) error {
	// Read manifest
	manifestPath := filepath.Join(root, "runeset.yaml")
	mf, err := types.ParseRunesetManifest(manifestPath)
	if err != nil {
		return err
	}

	castsDir := filepath.Join(root, "casts")
	if !utils.IsDirectory(castsDir) {
		return fmt.Errorf("runeset %s missing required 'casts/' directory", root)
	}

	// Build execution context map (read-only)
	ctx := buildContextFromManifest(mf, opts)

	// Merge runeset values (collect first, resolve later)
	mergedValues, err := mergeRunesetValuesTemplated(mf, root, ctx.GetValues(), opts)
	if err != nil {
		return err
	}

	// Gather casts
	castFiles, err := gatherRunesetCasts(castsDir)
	if err != nil {
		return err
	}

	// Render casts
	rendered, err := renderRunesetCasts(root, castFiles, mergedValues, ctx.GetValues())
	if err != nil {
		return err
	}

	if opts.renderOnly {
		for _, b := range rendered {
			fmt.Println(string(b))
			fmt.Println("---")
		}
		return nil
	}

	// Build ResourceInfo from rendered casts
	info := &ResourceInfo{
		FilesByType:      make(map[string][]string),
		ServicesByFile:   make(map[string][]*types.Service),
		SecretsByFile:    make(map[string][]*types.Secret),
		ConfigmapsByFile: make(map[string][]*types.Configmap),
		TotalResources:   0,
		SourceArguments:  []string{root},
	}

	fmt.Println("🧩 Rendering and validating runeset casts...")
	var errorMessages []string
	for i, b := range rendered {
		fileName := filepath.Base(castFiles[i])
		fmt.Printf("- %-20s", fileName)
		dotsNeeded := 35 - (2 + len(fileName))
		if dotsNeeded < 3 {
			dotsNeeded = 3
		}
		fmt.Print(strings.Repeat(".", dotsNeeded))
		fmt.Print(" ")

		cf, err := types.ParseCastFileFromBytes(b, ctx.Namespace)
		if err != nil {
			fmt.Println("❌")
			return fmt.Errorf("failed to parse rendered YAML %s: %w", fileName, err)
		}
		if lintErrs := cf.Lint(); len(lintErrs) > 0 {
			fmt.Println("❌")
			for _, le := range lintErrs {
				errorMessages = append(errorMessages, fmt.Sprintf("%s: %s", fileName, le.Error()))
			}
			continue
		}
		fmt.Println("✓")

		if svcs, err := cf.GetServices(); err != nil {
			errorMessages = append(errorMessages, fmt.Sprintf("%s: failed to extract services: %v", fileName, err))
		} else if len(svcs) > 0 {
			info.ServicesByFile[fileName] = svcs
			info.TotalResources += len(svcs)
			info.FilesByType["Service"] = append(info.FilesByType["Service"], fileName)
		}
		if secs, err := cf.GetSecrets(); err != nil {
			errorMessages = append(errorMessages, fmt.Sprintf("%s: failed to extract secrets: %v", fileName, err))
		} else if len(secs) > 0 {
			info.SecretsByFile[fileName] = secs
			info.TotalResources += len(secs)
			info.FilesByType["Secret"] = append(info.FilesByType["Secret"], fileName)
		}
		if cfgs, err := cf.GetConfigmaps(); err != nil {
			errorMessages = append(errorMessages, fmt.Sprintf("%s: failed to extract configmaps: %v", fileName, err))
		} else if len(cfgs) > 0 {
			info.ConfigmapsByFile[fileName] = cfgs
			info.TotalResources += len(cfgs)
			info.FilesByType["Configmap"] = append(info.FilesByType["Configmap"], fileName)
		}
	}
	if len(errorMessages) > 0 {
		fmt.Println("❌ Validation errors:")
		for _, m := range errorMessages {
			fmt.Printf("  - %s\n", m)
		}
		return fmt.Errorf("validation failed for one or more rendered casts")
	}

	// Print banner and resource info
	printCastBanner([]string{root}, opts.detach)
	printResourceInfo(info, opts)

	// runRunesetCast now only renders + validates a runeset directory; the apply
	// path moved to the unified Cast pipeline (runCast → resolve → render → Cast
	// RPC). It is retained as the render/lint helper exercised by --render and
	// --dry-run.
	fmt.Println("✅ Validation successful!")
	fmt.Println("💬 Use 'rune cast' (without --render/--dry-run) to deploy.")
	return nil
}

// mergeInto merges src into dst (map[string]interface{}), overwriting on conflict.
func mergeInto(dst, src map[string]interface{}) {
	if src == nil {
		return
	}
	for k, v := range src {
		if mv, ok := v.(map[string]interface{}); ok {
			if existing, ok2 := dst[k].(map[string]interface{}); ok2 {
				mergeInto(existing, mv)
				dsf := existing
				dst[k] = dsf
			} else {
				dst[k] = cloneMap(mv)
			}
			continue
		}
		dst[k] = v
	}
}

func cloneMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return nil
	}
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if cm, ok := v.(map[string]interface{}); ok {
			out[k] = cloneMap(cm)
		} else {
			out[k] = v
		}
	}
	return out
}

// applySetValues applies key=value pairs to a nested map using dot-notation keys.
func applySetValues(target map[string]interface{}, sets []string) error {
	for _, s := range sets {
		parts := strings.SplitN(s, "=", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid --set entry %q, expected key=value", s)
		}
		keyPath := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		setNestedValue(target, keyPath, val)
	}
	return nil
}

func setNestedValue(target map[string]interface{}, path string, val interface{}) {
	segments := strings.Split(path, ".")
	m := target
	for i := 0; i < len(segments)-1; i++ {
		seg := segments[i]
		child, ok := m[seg]
		if !ok {
			child = make(map[string]interface{})
			m[seg] = child
		}
		cm, ok := child.(map[string]interface{})
		if !ok {
			cm = make(map[string]interface{})
			m[seg] = cm
		}
		m = cm
	}
	m[segments[len(segments)-1]] = val
}

// readEnvValues reads environment variables with prefix RUNE_VALUES_ and converts them
// into a nested map using double underscore (__) to denote nesting, and single underscore
// for keys (e.g., RUNE_VALUES_app__env__LOG_LEVEL=info -> values.app.env.LOG_LEVEL=info)
func readEnvValues() map[string]interface{} {
	out := make(map[string]interface{})
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "RUNE_VALUES_") {
			continue
		}
		kv := strings.SplitN(strings.TrimPrefix(e, "RUNE_VALUES_"), "=", 2)
		if len(kv) != 2 {
			continue
		}
		keyPart := kv[0]
		val := kv[1]
		// Convert __ to dot for nesting
		path := strings.ReplaceAll(keyPart, "__", ".")
		// Lowercase top-level segment names like app; keep exact key for leafs
		setNestedValue(out, path, val)
	}
	return out
}

// readValuesFile reads each file once, as it can be a pipe.
func (o *castOptions) readValuesFile(path string) ([]byte, error) {
	if b, ok := o.valuesRead[path]; ok {
		return b, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if o.valuesRead == nil {
		o.valuesRead = map[string][]byte{}
	}
	o.valuesRead[path] = b
	return b, nil
}

// mergeRunesetValues merges values from runeset manifest, values dir, env, values files,
// and --set flags (in order).
func mergeRunesetValues(mf types.RunesetManifest, root string, opts *castOptions) (map[string]interface{}, error) {
	merged := make(map[string]interface{})
	mergeInto(merged, mf.Defaults)

	// values directory (optional): merge all *.yaml/*.yml in lexicographic order
	if err := mergeValuesFromDir(filepath.Join(root, "values"), merged); err != nil {
		return nil, err
	}
	mergeInto(merged, readEnvValues())
	for _, vf := range opts.valuesFiles {
		b, err := opts.readValuesFile(vf)
		if err != nil {
			return nil, fmt.Errorf("failed to read values file %s: %w", vf, err)
		}
		// Pre-quote unquoted placeholders to avoid YAML parse errors
		text := utils.PreQuoteUnquotedPlaceholders(string(b))
		var m map[string]interface{}
		if err := yaml.Unmarshal([]byte(text), &m); err != nil {
			return nil, fmt.Errorf("failed to parse values file %s: %w", vf, err)
		}
		mergeInto(merged, m)
	}
	if err := applySetValues(merged, opts.setValues); err != nil {
		return nil, err
	}
	return merged, nil
}

// mergeCastFileValues builds the values map for a non-runeset cast.
// Mirrors the runeset path's merging order minus the manifest defaults
// and `values/` directory:
//
//  1. RUNE_VALUES_FOO=bar env (lowest precedence)
//  2. --values files in argv order (last wins)
//  3. --set key=value flags (highest precedence)
//
// Returns an empty map (nil-safe) when the operator passed no value
// sources at all — that's the "plain cast file, no templating" path
// and gets short-circuited before any rendering happens.
func mergeCastFileValues(opts *castOptions) (map[string]interface{}, error) {
	if len(opts.valuesFiles) == 0 && len(opts.setValues) == 0 {
		// Don't even read env in this case — values are strictly opt-in
		// for plain cast files. (Operators relying on RUNE_VALUES_ env
		// already have a values file or --set somewhere in their chain.)
		return map[string]interface{}{}, nil
	}
	merged := readEnvValues()
	for _, vf := range opts.valuesFiles {
		b, err := opts.readValuesFile(vf)
		if err != nil {
			return nil, fmt.Errorf("failed to read values file %s: %w", vf, err)
		}
		text := utils.PreQuoteUnquotedPlaceholders(string(b))
		var m map[string]interface{}
		if err := yaml.Unmarshal([]byte(text), &m); err != nil {
			return nil, fmt.Errorf("failed to parse values file %s: %w", vf, err)
		}
		mergeInto(merged, m)
	}
	if err := applySetValues(merged, opts.setValues); err != nil {
		return nil, err
	}
	// Final templating fixpoint so values can reference each other,
	// matching the runeset path's behaviour.
	r := utils.NewRenderer(".", merged, map[string]interface{}{})
	if err := r.RenderValuesMapFixpoint(merged, 3); err != nil {
		return nil, err
	}
	return merged, nil
}

// castMode returns the same "apply" / "dry-run" / "render" string
// buildContextFromManifest uses, derived from opts. Lets the
// non-runeset render path expose `.Mode` to templates symmetrically.
func castMode(opts *castOptions) string {
	if opts.renderOnly {
		return "render"
	}
	if opts.dryRun {
		return "dry-run"
	}
	return "apply"
}

// renderCastFileBytes runs file's bytes through the same template
// engine the runeset path uses, with the supplied values + a minimal
// ctx (just namespace/mode). Without values, it only fills in that ctx.
func renderCastFileBytes(filePath string, content []byte, values map[string]interface{}, namespace, mode string) ([]byte, error) {
	if len(values) == 0 {
		// Not the full engine, which changes more than the references.
		return contextRef.ReplaceAllFunc(content, func(ref []byte) []byte {
			if bytes.Contains(ref, []byte("namespace")) {
				return []byte(namespace)
			}
			return []byte(mode)
		}), nil
	}
	ctx := map[string]interface{}{
		"namespace": namespace,
		"mode":      mode,
		"Namespace": namespace,
		"Mode":      mode,
	}
	r := utils.NewRenderer(filepath.Dir(filePath), values, ctx)
	out, err := r.RenderString(string(content), 0)
	if err != nil {
		return nil, fmt.Errorf("render %s: %w", filePath, err)
	}
	return []byte(out), nil
}

// mergeRunesetValuesTemplated collects all values plainly, then resolves templated strings
// using the fully merged map. This requires templated scalars in YAML files to be quoted.
func mergeRunesetValuesTemplated(mf types.RunesetManifest, root string, ctx map[string]interface{}, opts *castOptions) (map[string]interface{}, error) {
	mv, err := mergeRunesetValues(mf, root, opts)
	if err != nil {
		return nil, err
	}
	// 7) Final resolve pass over merged map (handles remaining templated strings)
	r := utils.NewRenderer(root, mv, ctx)
	if err := r.RenderValuesMapFixpoint(mv, 3); err != nil {
		return nil, err
	}
	return mv, nil
}

// mergeValuesFromDir merges all YAML files in a directory into target in lexicographic order.
func mergeValuesFromDir(dir string, target map[string]interface{}) error {
	if !utils.IsDirectory(dir) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("failed to read values file %s: %w", f, err)
		}
		// Pre-quote unquoted placeholders to avoid YAML parse errors
		text := utils.PreQuoteUnquotedPlaceholders(string(b))
		var m map[string]interface{}
		if err := yaml.Unmarshal([]byte(text), &m); err != nil {
			return fmt.Errorf("failed to parse values file %s: %w", f, err)
		}
		mergeInto(target, m)
	}
	return nil
}

// buildContextFromManifest constructs the context map used by renderer from manifest and flags.
func buildContextFromManifest(mf types.RunesetManifest, opts *castOptions) types.RunesetContext {
	// effective namespace
	effectiveNS := opts.releaseHome(mf.Namespace)
	release := utils.PickFirstNonEmpty(opts.releaseName, mf.Name)

	// Build execution context map (read-only)
	mode := "apply"
	if opts.renderOnly {
		mode = "render"
	} else if opts.dryRun {
		mode = "dry-run"
	}

	// Build context map
	return types.RunesetContext{
		Namespace:   effectiveNS,
		Mode:        mode,
		ReleaseName: release,
		Runeset:     mf,
	}
}

// gatherRunesetCasts gathers all YAML casts in a directory.
func gatherRunesetCasts(castsDir string) ([]string, error) {
	castFiles, err := utils.GetYAMLFilesInDirectory(castsDir, false)
	if err != nil {
		return nil, err
	}
	if len(castFiles) == 0 {
		return nil, fmt.Errorf("no YAML casts found under %s", castsDir)
	}
	// Deterministic order
	slices.Sort(castFiles)
	return castFiles, nil
}

// renderRunesetCasts renders all casts in a directory into bytes.
func renderRunesetCasts(root string, castFiles []string, mergedValues map[string]interface{}, ctx map[string]interface{}) ([][]byte, error) {

	// Create renderer
	r := utils.NewRenderer(root, mergedValues, ctx)

	// Render each cast into bytes
	rendered := make([][]byte, 0, len(castFiles))
	for _, p := range castFiles {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("failed to read cast %s: %w", p, err)
		}
		out, err := r.RenderString(string(b), 0)
		if err != nil {
			return nil, fmt.Errorf("render error in %s: %w", p, err)
		}
		rendered = append(rendered, []byte(out))
	}

	return rendered, nil

}

// Limits on what a package unpacks to, since a small archive can hold a lot.
// Tests lower them.
var (
	maxUnpackedBytes   int64 = 1 << 30
	maxUnpackedEntries       = 10_000
)

// extractRunesetArchive extracts the entries of a .runeset.tgz that wanted
// accepts, or all if it is nil, into a temporary directory. It leaves links out
// and returns their paths, for refuseLinks to check.
func extractRunesetArchive(archivePath string, wanted func(name string) bool) (dir string, links []string, err error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", nil, fmt.Errorf("not a .tgz archive (%w). If it was downloaded, the server may have sent a web page "+
			"instead, such as a sign-in page", err)
	}
	defer gz.Close()
	tr := tar.NewReader(limitUnpacked(gz))

	tmpDir, err := os.MkdirTemp("", "runeset-*")
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	next := limitedEntries(tr, wanted)
	for {
		hdr, err := next()
		if err == io.EOF {
			return tmpDir, links, nil
		}
		if err != nil {
			return "", nil, err
		}
		// Safely construct target path to prevent directory traversal
		target, err := utils.SafePath(tmpDir, hdr.Name)
		if err != nil {
			return "", nil, fmt.Errorf("unsafe archive entry: %w", err)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(target, 0755)
		case tar.TypeReg:
			err = extractFile(tr, hdr, target)
		case tar.TypeSymlink, tar.TypeLink:
			links = append(links, target)
		}
		if err != nil {
			return "", nil, err
		}
	}
}

// limitUnpacked limits all that is decompressed, also headers, which tar reads
// on its own and which can be most of the archive. Each entry has some room for them.
func limitUnpacked(r io.Reader) io.Reader {
	return &unpackLimit{r: r, left: maxUnpackedBytes + 4096*int64(maxUnpackedEntries)}
}

type unpackLimit struct {
	r    io.Reader
	left int64
}

func (l *unpackLimit) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, errUnpacksToMore()
	}
	return n, err
}

func errUnpacksToMore() error {
	return fmt.Errorf("the archive unpacks to more than the limit of %d bytes", maxUnpackedBytes)
}

// limitedEntries returns the entries of tr that wanted accepts, one per call,
// and fails when they pass a limit. Parent directories count too, as they are
// created whether or not the archive lists them. So does each repeat of a name.
func limitedEntries(tr *tar.Reader, wanted func(name string) bool) func() (*tar.Header, error) {
	var size int64
	count := countEntries()
	return func() (*tar.Header, error) {
		for {
			hdr, err := tr.Next()
			if err != nil {
				return nil, err
			}
			// Skipping an entry still means decompressing it.
			if hdr.Size > maxUnpackedBytes-size {
				return nil, errUnpacksToMore()
			}
			size += hdr.Size
			if wanted != nil && !wanted(hdr.Name) {
				continue
			}
			return hdr, count(hdr.Name)
		}
	}
}

// countEntries returns a function that takes the name of each entry in turn,
// and fails when there are too many.
func countEntries() func(name string) error {
	var entries int
	seen := map[string]bool{}
	return func(name string) error {
		for p := path.Clean(name); p != "." && p != "/" && !seen[p] && len(seen) <= maxUnpackedEntries; p = path.Dir(p) {
			seen[p] = true
		}
		if entries++; max(entries, len(seen)) > maxUnpackedEntries {
			return fmt.Errorf("the package holds more than the limit of %d files and directories", maxUnpackedEntries)
		}
		return nil
	}
}

func extractFile(tr *tar.Reader, hdr *tar.Header, target string) error {
	if hdr.Size > utils.MAX_FILE_SIZE {
		return fmt.Errorf("file too large: %s (%d bytes, max %d bytes)", hdr.Name, hdr.Size, utils.MAX_FILE_SIZE)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(out, tr, hdr.Size); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// refuseLinks returns an error if one of links is among the casts or values of
// the runeset at root. Without it the cast would deploy less than it should, and
// prune what is missing.
func refuseLinks(root string, links []string) error {
	for _, link := range links {
		rel, err := filepath.Rel(root, link)
		if err != nil {
			return err
		}
		if dir, _, _ := strings.Cut(filepath.ToSlash(rel), "/"); dir == "casts" || dir == "values" {
			return fmt.Errorf("%s is a link, which isn't supported in a package; replace it with what it points to", rel)
		}
	}
	return nil
}

// publicURL is u without the parts that can hold a secret: the username,
// password, query and fragment.
func publicURL(u *url.URL) string {
	public := *u
	public.User, public.RawQuery, public.ForceQuery, public.Fragment, public.RawFragment = nil, "", false, "", ""
	return public.String()
}

// urlScheme matches the start of a URL, also one with a slash missing. A single
// letter is a Windows drive.
var urlScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]+:/+`)

// showSource is source as an error may show it.
func showSource(source string) string {
	scheme := urlScheme.FindString(source)
	if scheme == "" {
		if strings.HasPrefix(source, "github.com/") {
			source, _, _ = strings.Cut(source, "?")
		}
		host, rest, _ := strings.Cut(source, "/")
		if at := strings.LastIndex(host, "@"); at >= 0 && strings.Contains(host, ":") {
			return host[at+1:] + "/" + rest
		}
		return source
	}
	u, err := url.Parse(source)
	// With a / in it, a password counts as part of the path.
	if err != nil || (u.Host != "github.com" && strings.Contains(u.Path, "@")) || (u.Host == "github.com" && credentialsInPath(u.Path)) {
		return scheme + "…"
	}
	return publicURL(u)
}

// checkRedirect refuses a redirect to plain http, which cast doesn't accept as a
// source either: anyone on the way could change the package. It also keeps the
// URL before it, which can hold a token, from the next server.
func checkRedirect(req *http.Request, via []*http.Request) error {
	req.Header.Del("Referer")
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing to be redirected from https to %s", req.URL.Scheme)
	}
	return nil
}

// downloadStall is how long a download may go without receiving anything.
// Tests shorten it.
var downloadStall = 30 * time.Second

// stallReader cancels the download behind r when nothing arrives in time.
type stallReader struct {
	r     io.Reader
	timer *time.Timer
}

func (s stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(downloadStall)
	}
	return n, err
}

// statusError is an answer from the server other than 200.
type statusError struct {
	code   int
	status string
}

func (e *statusError) Error() string {
	if e.code == http.StatusTooManyRequests || e.code == http.StatusForbidden {
		return e.status + " (rate limited or forbidden)"
	}
	return e.status
}

// downloadRunesetArchive saves the archive at location to a temp file, which
// the caller removes. Its errors don't contain location.
func downloadRunesetArchive(location string) (path string, err error) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	timer := time.AfterFunc(downloadStall, func() {
		cancel(fmt.Errorf("nothing received for %s", downloadStall))
	})
	defer timer.Stop()
	defer func() {
		if err == nil {
			return
		}
		// Its text has the URL in it.
		var withURL *url.Error
		if errors.As(err, &withURL) {
			err = withURL.Err
		}
		// So does this one, with the URL redirected to.
		if strings.Contains(err.Error(), "Location header") {
			err = errors.New("the server sent an invalid redirect")
		}
		path, err = "", fmt.Errorf("download failed: %w", err)
	}()

	client := &http.Client{CheckRedirect: checkRedirect, Timeout: time.Hour}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "rune-cli/1 runeset-fetch")
	// Otherwise a server may label the archive as compressed, and it is unpacked here.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	timer.Reset(downloadStall)
	if resp.StatusCode != http.StatusOK {
		return "", &statusError{resp.StatusCode, resp.Status}
	}
	tmpFile, err := os.CreateTemp("", "runeset-*.tgz")
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, tmpFile.Close())
		if err != nil {
			_ = os.Remove(tmpFile.Name())
		}
	}()
	if err := copyAtMost(tmpFile, stallReader{resp.Body, timer}, utils.MAX_FILE_SIZE); err != nil {
		return "", err
	}
	return tmpFile.Name(), nil
}

// copyAtMost copies src to dst, and fails if src has more than limit bytes.
func copyAtMost(dst io.Writer, src io.Reader, limit int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("larger than the limit of %d bytes", limit)
	}
	return nil
}

// githubSource is a runeset in a GitHub repository, written as
// github.com/org/repo/path@ref, with or without https:// in front.
type githubSource struct {
	org, repo, path, ref string
}

func parseGitHubSource(source string) (githubSource, error) {
	trimmed := strings.TrimPrefix(source, "https://")
	if host, _, _ := strings.Cut(trimmed, "/"); strings.Contains(host, "@") || strings.Contains(source, "?") {
		return githubSource{}, fmt.Errorf("invalid GitHub source %q (expected github.com/org/repo/path@ref, "+
			"without a username, password or query)", showSource(source))
	}
	location, ref, _ := strings.Cut(trimmed, "@")
	if ref == "" {
		ref = "main"
	}
	parts := strings.SplitN(location, "/", 4)
	if len(parts) < 3 || parts[0] != "github.com" || parts[1] == "" || parts[2] == "" {
		return githubSource{}, fmt.Errorf("invalid GitHub source %q (expected github.com/org/repo/path@ref)", showSource(source))
	}
	gh := githubSource{org: parts[1], repo: parts[2], ref: ref}
	if len(parts) == 4 {
		gh.path = strings.Trim(path.Clean("./"+parts[3]), "/")
	}
	if gh.path == "." {
		gh.path = ""
	}
	return gh, nil
}

// holds reports whether an archive entry is in the runeset's directory. GitHub
// puts the whole repository in one directory named after it and the ref.
func (gh githubSource) holds(name string) bool {
	_, name, _ = strings.Cut(strings.TrimPrefix(name, "./"), "/")
	name = path.Clean(name)
	return gh.path == "" || name == gh.path || strings.HasPrefix(name, gh.path+"/")
}

// githubArchives serves repositories as archives. Tests replace it.
var githubArchives = "https://codeload.github.com"

// fetch downloads the repository into tmpDir, which the caller removes, and
// returns the runeset's directory in it.
func (gh githubSource) fetch() (root, tmpDir string, err error) {
	archive, err := downloadRunesetArchive(fmt.Sprintf("%s/%s/%s/tar.gz/%s", githubArchives, gh.org, gh.repo, (&url.URL{Path: gh.ref}).EscapedPath()))
	var answer *statusError
	if errors.As(err, &answer) && answer.code == http.StatusNotFound {
		return "", "", fmt.Errorf("github.com/%s/%s has no branch, tag or commit %q, doesn't exist, or is private. "+
			"The ref goes after an @, and is main without one", gh.org, gh.repo, gh.ref)
	}
	if err != nil {
		return "", "", fmt.Errorf("github.com/%s/%s at %s: %w", gh.org, gh.repo, gh.ref, err)
	}
	defer os.Remove(archive)

	tmpDir, links, err := extractRunesetArchive(archive, gh.holds)
	if err != nil {
		return "", "", fmt.Errorf("github.com/%s/%s at %s: %w", gh.org, gh.repo, gh.ref, err)
	}
	root = tmpDir
	if entries, _ := os.ReadDir(root); len(entries) == 1 && entries[0].IsDir() {
		root = filepath.Join(root, entries[0].Name())
	}
	root, err = utils.SafePath(root, gh.path)
	if err == nil && !utils.FileExists(filepath.Join(root, "runeset.yaml")) {
		err = fmt.Errorf("no runeset.yaml in %q of github.com/%s/%s at %s", "/"+gh.path, gh.org, gh.repo, gh.ref)
	}
	if err == nil {
		err = refuseLinks(root, links)
	}
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", "", err
	}
	return root, tmpDir, nil
}
