// Command check refreshes every checksum a plugin manifest declares, validates the
// manifest the way the tool-center client does, and records the outcome in the
// manifest's check_result field.
//
// It is a single-file program on purpose: run it with `go run scripts/check.go`
// (no go.mod, no dependencies outside the standard library).
//
// Usage:
//
//	go run scripts/check.go [folder]   # folder defaults to "plugins"
//
// For every manifest the command
//  1. discards the check_result of the previous run,
//  2. refreshes the sha256 of every file it lists (remote files are downloaded into
//     a throwaway .temp/ directory below the manifest),
//  3. validates the manifest, and
//  4. writes the refreshed checksums plus the new check_result back.
//
// check_result is "pass" when nothing is wrong, otherwise it holds one reason per
// line. The aggregation step only accepts manifests whose check_result is "pass".
//
// The validation rules mirror the client: keep them in sync with
// internal/infrastructure/registry/{puller,installer,loader}.go of tool-center and
// with scripts/aggregate.go.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	manifestName          = "manifest.json"
	manifestSchemaVersion = "1.0"
	pluginSchemaVersion   = "2.0"
	pluginJSONName        = "plugin.json"
	tempDirName           = ".temp"
	passResult            = "pass"

	chunkSize     = 1 << 20
	maxRemoteSize = 512 << 20 // the same ceiling the installer enforces
	remoteTimeout = 60 * time.Second
	userAgent     = "tool-center-check"
)

var (
	// idPattern is the client's plugin id pattern: the id becomes a directory name.
	idPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	// platformPattern matches "any" or a GOOS/GOARCH pair.
	platformPattern = regexp.MustCompile(`^(any|[a-z0-9]+/[a-z0-9]+)$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// manifest mirrors the published manifest schema. check_result is appended by this
// command; the client ignores unknown root fields.
type manifest struct {
	SchemaVersion string     `json:"schemaVersion"`
	ID            string     `json:"id"`
	Version       string     `json:"version"`
	Artifacts     []artifact `json:"artifacts"`
	CheckResult   string     `json:"check_result,omitempty"`
}

type artifact struct {
	Platforms []string           `json:"platforms"`
	Files     map[string]fileRef `json:"files"`
}

type fileRef struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// pluginJSON is the subset of plugin.json this command needs.
type pluginJSON struct {
	SchemaVersion string `json:"schemaVersion"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	Version       string `json:"version"`
}

func main() {
	folder := "plugins"
	if len(os.Args) > 1 {
		folder = os.Args[1]
	}

	manifests, err := findManifests(folder)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	if len(manifests) == 0 {
		fmt.Fprintf(os.Stderr, "error: no %s found under %s\n", manifestName, folder)
		os.Exit(1)
	}

	cache := make(map[string]string)
	passed, failed, files, updated := 0, 0, 0, 0
	for _, manifestPath := range manifests {
		c := newChecker(manifestPath, cache)
		if c.run() {
			passed++
		} else {
			failed++
		}
		files += c.fileCount
		updated += c.updated
	}

	fmt.Printf("check: %d manifest(s), %d pass, %d failed, %d file(s) synced, %d checksum(s) updated\n",
		len(manifests), passed, failed, files, updated)
	if failed > 0 {
		os.Exit(1)
	}
}

// findManifests collects every manifest.json below folder, skipping hidden
// directories (.git, .temp, ...).
func findManifests(folder string) ([]string, error) {
	info, err := os.Stat(folder)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", folder)
	}

	var manifests []string
	err = filepath.WalkDir(folder, func(entryPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entryPath != folder && strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Name() == manifestName {
			manifests = append(manifests, entryPath)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(manifests)
	return manifests, nil
}

// checker walks one manifest through clear -> sync -> validate -> write.
type checker struct {
	path    string
	display string
	dir     string
	m       *manifest
	cache   map[string]string

	fileCount int
	updated   int
	reasons   int

	client   *http.Client
	tempRoot string
	runDir   string
}

func newChecker(manifestPath string, cache map[string]string) *checker {
	return &checker{
		path:     manifestPath,
		display:  manifestPath,
		dir:      filepath.Dir(manifestPath),
		cache:    cache,
		client:   &http.Client{Timeout: remoteTimeout},
		tempRoot: filepath.Join(filepath.Dir(manifestPath), tempDirName),
	}
}

// run reports whether the manifest passed. It never returns an error: problems are
// recorded in check_result and reported on stderr.
func (c *checker) run() bool {
	defer c.cleanup()

	original, err := os.ReadFile(c.path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s: cannot read manifest: %v\n", c.display, err)
		return false
	}
	var decoded manifest
	if err := json.Unmarshal(original, &decoded); err != nil {
		// A manifest that does not parse cannot carry a result; the aggregation step
		// skips it for the same reason.
		fmt.Fprintf(os.Stderr, "error: %s: cannot parse manifest: %v\n", c.display, err)
		return false
	}
	c.m = &decoded

	// 1. Discard the previous round: this run starts from a clean slate.
	c.m.CheckResult = ""

	// 2. Refresh every checksum. Failures already become reasons, so the manifest is
	// still written with the checksums that could be refreshed.
	c.syncFiles()

	// 3. Validate the manifest itself.
	c.validate()

	// 4. Record the outcome: reasons were appended (dropping "pass") as they were
	// found, so an empty value means nothing went wrong.
	if c.reasons == 0 {
		switch c.m.CheckResult {
		case "", passResult:
			c.m.CheckResult = passResult
		default:
			// A non-pass result here records a problem from an earlier stage of this
			// run; never hide it behind a pass.
		}
	}

	encoded, err := encodeJSON(c.m)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s: cannot encode manifest: %v\n", c.display, err)
		return false
	}
	if !bytes.Equal(original, encoded) {
		if err := os.WriteFile(c.path, encoded, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: cannot write manifest: %v\n", c.display, err)
			return false
		}
	}

	if c.reasons > 0 {
		c.report()
		return false
	}
	return true
}

// report prints every reason to stderr, as an Actions annotation when running in CI.
func (c *checker) report() {
	for _, line := range strings.Split(c.m.CheckResult, "\n") {
		if line == "" {
			continue
		}
		fmt.Fprintf(os.Stderr, "error: %s: %s\n", c.display, line)
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			fmt.Printf("::warning file=%s::%s\n", c.display, line)
		}
	}
}

// reason records one problem. "pass" never survives a reason.
func (c *checker) reason(format string, args ...any) {
	c.reasons++
	c.m.CheckResult = appendReason(c.m.CheckResult, fmt.Sprintf(format, args...))
}

// appendReason adds reason to the newline-separated result, dropping "pass" and
// duplicate lines.
func appendReason(current, reason string) string {
	var kept []string
	for _, line := range strings.Split(current, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == passResult {
			continue
		}
		kept = append(kept, line)
	}
	for _, line := range kept {
		if line == reason {
			return strings.Join(kept, "\n")
		}
	}
	return strings.Join(append(kept, reason), "\n")
}

// syncFiles refreshes the declared sha256 of every file the manifest lists.
// Structurally broken entries are skipped here: validate reports them once.
func (c *checker) syncFiles() {
	for index := range c.m.Artifacts {
		art := &c.m.Artifacts[index]
		for _, installPath := range sortedKeys(art.Files) {
			ref := art.Files[installPath]
			c.fileCount++

			url := strings.TrimSpace(ref.URL)
			if !syncable(installPath, url) {
				continue
			}

			var digest string
			var err error
			if isRemote(url) {
				digest, err = c.remoteDigest(url, index, installPath)
			} else {
				digest, err = c.localDigest(url)
			}
			if err != nil {
				c.reason("artifact #%d: %s: cannot sync %s: %v", index, installPath, url, err)
				continue
			}

			if !strings.EqualFold(ref.SHA256, digest) {
				fmt.Printf("updated %s %s: %s -> %s\n", c.display, installPath, shortSum(ref.SHA256), shortSum(digest))
				ref.SHA256 = digest
				art.Files[installPath] = ref
				c.updated++
			}
		}
	}
}

// syncable reports whether an entry is well formed enough to have a checksum
// computed. validate owns the diagnosis for the others.
func syncable(installPath, url string) bool {
	if _, err := safeInstallPath(installPath); err != nil {
		return false
	}
	if url == "" || strings.HasPrefix(url, "file:") {
		return false
	}
	if isRemote(url) {
		return true
	}
	if strings.Contains(url, ":") || strings.HasPrefix(url, "/") || strings.HasPrefix(url, `\`) {
		return false
	}
	clean := path.Clean(strings.ReplaceAll(url, `\`, "/"))
	return clean != ".." && !strings.HasPrefix(clean, "../")
}

// localDigest hashes a file that ships next to the manifest.
func (c *checker) localDigest(url string) (string, error) {
	file, err := os.Open(localPath(c.path, url))
	if err != nil {
		return "", err
	}
	defer file.Close()
	return hashReader(file)
}

// remoteDigest downloads a remote file into .temp/, hashes it and deletes it again.
func (c *checker) remoteDigest(url string, artifactIndex int, installPath string) (string, error) {
	if digest, ok := c.cache[url]; ok {
		return digest, nil
	}
	if err := c.ensureRunDir(); err != nil {
		return "", err
	}

	name := sanitize(path.Base(url))
	if name == "" || name == "." || name == "/" {
		name = "download"
	}
	target := filepath.Join(c.runDir, fmt.Sprintf("%d-%s-%s", artifactIndex, sanitize(installPath), name))
	defer os.Remove(target)

	digest, err := downloadDigest(c.client, url, target)
	if err != nil {
		return "", err
	}
	c.cache[url] = digest
	return digest, nil
}

func (c *checker) ensureRunDir() error {
	if c.runDir != "" {
		return nil
	}
	if err := os.MkdirAll(c.tempRoot, 0o755); err != nil {
		return err
	}
	runDir, err := os.MkdirTemp(c.tempRoot, "run-")
	if err != nil {
		return err
	}
	c.runDir = runDir
	return nil
}

// cleanup removes the per-manifest scratch directory; the shared .temp/ goes away
// only when nothing else lives in it.
func (c *checker) cleanup() {
	if c.runDir != "" {
		_ = os.RemoveAll(c.runDir)
	}
	_ = os.Remove(c.tempRoot)
}

// downloadDigest fetches url into target and returns the sha256 of the response.
func downloadDigest(client *http.Client, url, target string) (string, error) {
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", userAgent)

	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %s", response.Status)
	}

	file, err := os.Create(target)
	if err != nil {
		return "", err
	}
	defer file.Close()

	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, digest), io.LimitReader(response.Body, maxRemoteSize+1))
	if err != nil {
		return "", err
	}
	if written == 0 {
		return "", errors.New("empty response")
	}
	if written > maxRemoteSize {
		return "", fmt.Errorf("larger than %d bytes", maxRemoteSize)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// hashReader returns the sha256 of a reader.
func hashReader(reader io.Reader) (string, error) {
	digest := sha256.New()
	if _, err := io.CopyBuffer(digest, reader, make([]byte, chunkSize)); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// validate applies the client's manifest rules. Every problem is recorded; nothing
// stops at the first one so the author sees the whole list at once.
func (c *checker) validate() {
	if c.m.SchemaVersion != manifestSchemaVersion {
		c.reason("manifest: schemaVersion is %q, want %q", c.m.SchemaVersion, manifestSchemaVersion)
	}

	id := strings.TrimSpace(c.m.ID)
	switch {
	case id == "":
		c.reason("manifest: id is missing")
	case id != filepath.Base(c.dir):
		c.reason("manifest: id %q does not match its directory %q", id, filepath.Base(c.dir))
	case !idPattern.MatchString(id) || id == "." || id == "..":
		c.reason("manifest: id %q is invalid: use letters, digits, dots, underscores and hyphens", id)
	}
	if strings.TrimSpace(c.m.Version) == "" {
		c.reason("manifest: version is missing")
	}
	if len(c.m.Artifacts) == 0 {
		c.reason("manifest: artifacts must be a non-empty array")
	}

	for index := range c.m.Artifacts {
		c.validateArtifact(index, &c.m.Artifacts[index])
	}
}

// validateArtifact checks one platform's file set, including its plugin.json.
func (c *checker) validateArtifact(index int, art *artifact) {
	if len(art.Platforms) == 0 {
		c.reason("artifact #%d: platforms must be a non-empty array", index)
	}
	for _, platform := range art.Platforms {
		if !platformPattern.MatchString(platform) {
			c.reason("artifact #%d: invalid platform %q; expected any or GOOS/GOARCH", index, platform)
		}
	}
	if len(art.Files) == 0 {
		c.reason("artifact #%d: files must be a non-empty object", index)
		return
	}

	for _, installPath := range sortedKeys(art.Files) {
		ref := art.Files[installPath]
		if _, err := safeInstallPath(installPath); err != nil {
			c.reason("artifact #%d: %v", index, err)
			continue
		}
		url := strings.TrimSpace(ref.URL)
		switch {
		case url == "":
			c.reason("artifact #%d: %s: missing url", index, installPath)
			continue
		case strings.HasPrefix(url, "file:"):
			c.reason("artifact #%d: %s: file: urls are not supported; use a relative path", index, installPath)
			continue
		}
		if !isRemote(url) {
			if strings.Contains(url, ":") || strings.HasPrefix(url, "/") || strings.HasPrefix(url, `\`) {
				c.reason("artifact #%d: %s: url %q must be relative or http(s)", index, installPath, url)
				continue
			}
			if clean := path.Clean(strings.ReplaceAll(url, `\`, "/")); clean == ".." || strings.HasPrefix(clean, "../") {
				c.reason("artifact #%d: %s: url %q references a file outside the plugin directory", index, installPath, url)
				continue
			}
		}
		if !sha256Pattern.MatchString(ref.SHA256) {
			c.reason("artifact #%d: %s: sha256 %q is invalid", index, installPath, ref.SHA256)
		}
	}

	c.validatePluginJSON(index, art)
}

// validatePluginJSON checks the plugin.json that ships with one platform's files.
// The client loads it after install, and it is the version the UI shows, so it must
// agree with the manifest exactly (the client compares versions as strings).
func (c *checker) validatePluginJSON(index int, art *artifact) {
	ref, ok := art.Files[pluginJSONName]
	if !ok {
		c.reason("artifact #%d: %s is missing", index, pluginJSONName)
		return
	}
	url := strings.TrimSpace(ref.URL)
	if url == "" || isRemote(url) || strings.HasPrefix(url, "file:") || strings.Contains(url, ":") || strings.HasPrefix(url, "/") {
		c.reason("artifact #%d: %s must be a local relative file", index, pluginJSONName)
		return
	}

	data, err := os.ReadFile(localPath(c.path, url))
	if err != nil {
		c.reason("artifact #%d: cannot read %s: %v", index, pluginJSONName, err)
		return
	}
	var plugin pluginJSON
	if err := json.Unmarshal(data, &plugin); err != nil {
		c.reason("artifact #%d: cannot parse %s: %v", index, pluginJSONName, err)
		return
	}
	if plugin.SchemaVersion != pluginSchemaVersion {
		c.reason("artifact #%d: %s schemaVersion is %q, want %q", index, pluginJSONName, plugin.SchemaVersion, pluginSchemaVersion)
	}
	if plugin.ID != strings.TrimSpace(c.m.ID) {
		c.reason("artifact #%d: %s declares id %q, manifest declares %q", index, pluginJSONName, plugin.ID, c.m.ID)
	}
	if strings.TrimSpace(plugin.Name) == "" {
		c.reason("artifact #%d: %s name is missing", index, pluginJSONName)
	}
	if plugin.Version != c.m.Version {
		c.reason("artifact #%d: %s version %q differs from the manifest version %q", index, pluginJSONName, plugin.Version, c.m.Version)
	}
}

// safeInstallPath validates an install path and returns it in slash form. Mirrors
// the client's rule: the path lands inside <plugin directory>/<id>/ and must not
// escape it.
func safeInstallPath(value string) (string, error) {
	if value == "" {
		return "", errors.New("empty install path")
	}
	slashed := strings.ReplaceAll(value, `\`, "/")
	if strings.HasPrefix(slashed, "/") || strings.Contains(slashed, ":") {
		return "", fmt.Errorf("install path %q must be relative", value)
	}
	clean := path.Clean(slashed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("install path %q escapes the plugin directory", value)
	}
	return clean, nil
}

// localPath resolves a manifest file reference against the manifest's directory.
func localPath(manifestPath, url string) string {
	local := filepath.FromSlash(url)
	if filepath.IsAbs(local) {
		return filepath.Clean(local)
	}
	return filepath.Join(filepath.Dir(manifestPath), local)
}

func isRemote(url string) bool {
	return strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://")
}

func sortedKeys(files map[string]fileRef) []string {
	keys := make([]string, 0, len(files))
	for key := range files {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// sanitize turns a path segment into a scratch file name that every platform
// accepts.
func sanitize(value string) string {
	return strings.NewReplacer(
		"/", "_", `\`, "_", ":", "_", "*", "_", "?", "_", `"`, "_", "<", "_", ">", "_", "|", "_",
	).Replace(value)
}

func shortSum(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	if sum == "" {
		return "(missing)"
	}
	return sum
}

// encodeJSON renders a manifest the same way the repository stores it: two-space
// indent, no HTML escaping, trailing newline.
func encodeJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}
