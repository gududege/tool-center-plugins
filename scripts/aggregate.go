// Command aggregate builds registry.json from the plugin manifests whose
// check_result is "pass".
//
// It is a single-file program on purpose: run it with `go run scripts/aggregate.go`
// (no go.mod, no dependencies outside the standard library).
//
// Usage:
//
//	go run scripts/aggregate.go [folder]   # folder defaults to "plugins"
//
// registry.json is written next to the scanned folder. Manifests that failed the
// check step are skipped, so a broken plugin disappears from the registry instead of
// breaking it for everyone.
//
// The rules mirror the client and scripts/check.go: keep them in sync with
// internal/infrastructure/registry/{puller,installer}.go of tool-center and with
// scripts/check.go.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	manifestName    = "manifest.json"
	pluginJSONName  = "plugin.json"
	registryName    = "registry.json"
	passResult      = "pass"
	registryVersion = 1
)

// manifest mirrors the published manifest schema.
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

// pluginJSON is the subset of plugin.json the registry needs for display metadata.
type pluginJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
	Navigation  struct {
		Group []string `json:"group"`
	} `json:"navigation"`
}

// registryDoc mirrors the generated registry.json. Field order is part of the
// contract: it keeps the committed file stable across runs.
type registryDoc struct {
	SchemaVersion int             `json:"schemaVersion"`
	GeneratedAt   string          `json:"generatedAt"`
	Plugins       []registryEntry `json:"plugins"`
}

type registryEntry struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description,omitempty"`
	Group       []string `json:"group,omitempty"`
	Platforms   []string `json:"platforms"`
	Manifest    string   `json:"manifest"`
}

func main() {
	folder := "plugins"
	if len(os.Args) > 1 {
		folder = os.Args[1]
	}

	root := filepath.Dir(filepath.Clean(folder))
	registryPath := filepath.Join(root, registryName)

	manifests, err := findManifests(folder)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	if len(manifests) == 0 {
		warn("no %s found under %s", manifestName, folder)
	}

	entries := make([]registryEntry, 0, len(manifests))
	skipped := 0
	for _, manifestPath := range manifests {
		entry, reason := aggregateEntry(manifestPath, root)
		if entry == nil {
			warn("%s: %s", manifestPath, reason)
			skipped++
			continue
		}
		entries = append(entries, *entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })

	// A registry is a namespace: the client rejects an index that lists the same id
	// twice, so refuse to write a broken one instead of publishing it.
	if duplicates := duplicateIDs(entries); len(duplicates) > 0 {
		for _, id := range duplicates {
			warn("registry already contains plugin id %q; refusing to write %s", id, registryName)
		}
		os.Exit(1)
	}

	doc := registryDoc{
		SchemaVersion: registryVersion,
		GeneratedAt:   stableGeneratedAt(registryPath, entries),
		Plugins:       entries,
	}
	if err := writeJSON(registryPath, doc); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}

	fmt.Printf("%s: %d plugin(s), %d skipped\n", registryName, len(entries), skipped)
}

// aggregateEntry turns one manifest into a registry entry, or explains why it was
// skipped. Only manifests the check step accepted may reach the registry.
func aggregateEntry(manifestPath, root string) (*registryEntry, string) {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Sprintf("cannot read manifest: %v", err)
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Sprintf("cannot parse manifest: %v", err)
	}

	if m.CheckResult != passResult {
		if firstLine := firstLine(m.CheckResult); firstLine != "" {
			return nil, "check_result is not pass: " + firstLine
		}
		return nil, "check_result is empty; run scripts/check.go first"
	}

	id := strings.TrimSpace(m.ID)
	if id == "" {
		return nil, "manifest id is missing"
	}
	if strings.TrimSpace(m.Version) == "" {
		return nil, "manifest version is missing"
	}
	if len(m.Artifacts) == 0 {
		return nil, "manifest has no artifacts"
	}

	platforms := make([]string, 0, len(m.Artifacts))
	for _, art := range m.Artifacts {
		for _, platform := range art.Platforms {
			if !contains(platforms, platform) {
				platforms = append(platforms, platform)
			}
		}
	}
	if len(platforms) == 0 {
		return nil, "manifest has no platforms"
	}

	plugin, reason := readPluginJSON(manifestPath, m.Artifacts[0])
	if plugin == nil {
		return nil, reason
	}

	rel, err := filepath.Rel(root, manifestPath)
	if err != nil {
		return nil, fmt.Sprintf("cannot resolve %s: %v", manifestPath, err)
	}

	return &registryEntry{
		ID:          id,
		Name:        plugin.Name,
		Version:     m.Version,
		Description: plugin.Description,
		Group:       plugin.Navigation.Group,
		Platforms:   platforms,
		Manifest:    filepath.ToSlash(rel),
	}, ""
}

// readPluginJSON loads the plugin.json of one artifact; the registry needs its
// display metadata.
func readPluginJSON(manifestPath string, art artifact) (*pluginJSON, string) {
	ref, ok := art.Files[pluginJSONName]
	if !ok {
		return nil, fmt.Sprintf("%s is missing", pluginJSONName)
	}
	url := strings.TrimSpace(ref.URL)
	if url == "" || strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") ||
		strings.HasPrefix(url, "file:") || strings.Contains(url, ":") || strings.HasPrefix(url, "/") {
		return nil, fmt.Sprintf("%s must be a local relative file", pluginJSONName)
	}

	data, err := os.ReadFile(filepath.Join(filepath.Dir(manifestPath), filepath.FromSlash(url)))
	if err != nil {
		return nil, fmt.Sprintf("cannot read %s: %v", pluginJSONName, err)
	}
	var plugin pluginJSON
	if err := json.Unmarshal(data, &plugin); err != nil {
		return nil, fmt.Sprintf("cannot parse %s: %v", pluginJSONName, err)
	}
	if strings.TrimSpace(plugin.Name) == "" {
		return nil, fmt.Sprintf("%s name is missing", pluginJSONName)
	}
	return &plugin, ""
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

func duplicateIDs(entries []registryEntry) []string {
	counts := make(map[string]int, len(entries))
	for _, entry := range entries {
		counts[entry.ID]++
	}
	var duplicates []string
	for id, count := range counts {
		if count > 1 {
			duplicates = append(duplicates, id)
		}
	}
	sort.Strings(duplicates)
	return duplicates
}

// stableGeneratedAt reuses the previous timestamp while the plugin list is
// unchanged, so CI stays quiet when nothing but the clock moved.
func stableGeneratedAt(registryPath string, entries []registryEntry) string {
	data, err := os.ReadFile(registryPath)
	if err != nil {
		return now()
	}
	var previous registryDoc
	if err := json.Unmarshal(data, &previous); err != nil {
		return now()
	}
	if previous.SchemaVersion != registryVersion {
		return now()
	}
	if len(previous.Plugins) == 0 && len(entries) == 0 {
		if previous.GeneratedAt != "" {
			return previous.GeneratedAt
		}
		return now()
	}
	old, err := json.Marshal(previous.Plugins)
	if err != nil {
		return now()
	}
	next, err := json.Marshal(entries)
	if err != nil {
		return now()
	}
	if !bytes.Equal(old, next) {
		return now()
	}
	if previous.GeneratedAt == "" {
		return now()
	}
	return previous.GeneratedAt
}

func now() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

// writeJSON stores the registry the way the repository keeps it: two-space indent,
// no HTML escaping, trailing newline.
func writeJSON(filePath string, value any) error {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode %s: %w", filePath, err)
	}
	if err := os.WriteFile(filePath, buffer.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", filePath, err)
	}
	return nil
}

// warn reports a skipped plugin, as a GitHub Actions annotation when running in CI.
func warn(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Printf("::warning::%s\n", message)
		return
	}
	fmt.Fprintf(os.Stderr, "warning: %s\n", message)
}

func firstLine(value string) string {
	line, _, _ := strings.Cut(value, "\n")
	return strings.TrimSpace(line)
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
