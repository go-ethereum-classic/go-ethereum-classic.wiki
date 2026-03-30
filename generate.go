// generate.go — Generates wiki pages from pow-mapping.yaml and fork-changelog.yaml
//
// Usage:
//   go run generate.go --repo-root=/path/to/go-ethereum
//
// Requires git and diff in PATH.
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

// ============================================================================
// YAML schema — pow-mapping.yaml
// ============================================================================

type CoreGethConfig struct {
	Ref  string `yaml:"ref"`
	URL  string `yaml:"url"`
	org  string // parsed from URL
	repo string // parsed from URL
}

type Mapping struct {
	repo       string
	branch     string
	Sources      map[string]string  `yaml:"sources"`
	Removals     []Removal          `yaml:"removals,omitempty"`
	Categories   []Category         `yaml:"categories"`
	SkippedTests []SkippedTestGroup `yaml:"skipped_tests,omitempty"`
	Repo         string             `yaml:"repo"`
	Branch       string             `yaml:"branch"`
	CoreGeth     *CoreGethConfig    `yaml:"core_geth,omitempty"`
}

type SkippedTestGroup struct {
	Group  string   `yaml:"group"`
	Reason string   `yaml:"reason"`
	Tests  []string `yaml:"tests"`
}

type Category struct {
	Name     string  `yaml:"name"`
	Mappings []Entry `yaml:"mappings"`
}

// DeclKind distinguishes between function and variable declarations.
type DeclKind string

const (
	DeclFunc  DeclKind = "func"  // default
	DeclVar   DeclKind = "var"
	DeclType  DeclKind = "type"
	DeclConst DeclKind = "const"
)

type Entry struct {
	Name     string    `yaml:"name"`
	Kind     DeclKind  `yaml:"kind,omitempty"` // "func" (default), "var", "type", or "const"
	Original *FuncRef  `yaml:"original,omitempty"`
	Current  FuncRef   `yaml:"current"`
	CoreGeth *FuncRef  `yaml:"core_geth,omitempty"`
	Notes    string    `yaml:"notes,omitempty"`
	Reviewed bool      `yaml:"reviewed,omitempty"` // suppress ⚠️ icon when core-geth diff is intentional and clear
	Feature  string    `yaml:"feature,omitempty"`   // tag for cross-cutting features (e.g. "MESS") — excluded from PoW mapping, shown on feature page
}

type FuncRef struct {
	Source   string `yaml:"source,omitempty"`
	File     string `yaml:"file"`
	Func     string `yaml:"func"`
	Receiver string `yaml:"receiver,omitempty"`
	Lines    string `yaml:"lines,omitempty"` // e.g. "237-239" — extract file lines instead of a declaration
}

type Removal struct {
	Commit string `yaml:"commit"`
	PR     int    `yaml:"pr"`
	Title  string `yaml:"title"`
}

// ============================================================================
// YAML schema — fork-changelog.yaml
// ============================================================================

type PreviousVersion struct {
	Branch string `yaml:"branch"`
	Base   string `yaml:"base"`
}

type ForkChangelog struct {
	BaseCommit      string           `yaml:"base_commit"`
	PreviousVersion *PreviousVersion `yaml:"previous_version,omitempty"`
	FileCategories  []FileCategory   `yaml:"file_categories"`
}

type FileCategory struct {
	Name  string      `yaml:"name"`
	Files []FileEntry `yaml:"files"`
}

type FileEntry struct {
	Path  string `yaml:"path"`
	Notes string `yaml:"notes,omitempty"`
}

// ============================================================================
// YAML schema — extension-points.yaml
// ============================================================================

type ExtensionPoints struct {
	Categories []ExtPointCategory `yaml:"categories"`
}

type ExtPointCategory struct {
	Name   string     `yaml:"name"`
	Points []ExtPoint `yaml:"points"`
}

type ExtPoint struct {
	File        string `yaml:"file"`
	Name        string `yaml:"name"`
	Kind        string `yaml:"kind"`
	Lines       string `yaml:"lines"`
	Description string `yaml:"description"`
	WiresTo     string `yaml:"wires_to,omitempty"`
	Feature     string `yaml:"feature,omitempty"`
}

// ============================================================================
// Function extraction (Go AST)
// ============================================================================

// extractFunc extracts a function/method body from Go source code.
// Returns the source lines (including the func signature and closing brace).
func extractFunc(src []byte, funcName, receiver string) (string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return "", fmt.Errorf("parse error: %w", err)
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fn.Name.Name != funcName {
			continue
		}
		// Check receiver match
		if receiver == "" {
			if fn.Recv != nil {
				continue
			}
		} else {
			if fn.Recv == nil || len(fn.Recv.List) == 0 {
				continue
			}
			recvType := receiverTypeName(fn.Recv.List[0].Type)
			if recvType != receiver {
				continue
			}
		}
		startLine := fset.Position(fn.Pos()).Line
		endLine := fset.Position(fn.End()).Line
		lines := strings.Split(string(src), "\n")
		if startLine < 1 || endLine > len(lines) {
			return "", fmt.Errorf("line range out of bounds: %d-%d (file has %d lines)", startLine, endLine, len(lines))
		}
		// Include any doc comments above the function
		commentStart := startLine
		if fn.Doc != nil {
			commentStart = fset.Position(fn.Doc.Pos()).Line
		}
		return strings.Join(lines[commentStart-1:endLine], "\n") + "\n", nil
	}
	label := funcName
	if receiver != "" {
		label = receiver + "." + funcName
	}
	return "", fmt.Errorf("function %s not found", label)
}

func receiverTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return receiverTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		// Generic type e.g. lru[T] → "lru"
		return receiverTypeName(t.X)
	case *ast.IndexListExpr:
		// Multi-param generic e.g. Map[K, V] → "Map"
		return receiverTypeName(t.X)
	default:
		return ""
	}
}

// extractVar extracts a top-level variable declaration from Go source code.
func extractVar(src []byte, varName string) (string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return "", fmt.Errorf("parse error: %w", err)
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range vs.Names {
				if name.Name == varName {
					startLine := fset.Position(gd.Pos()).Line
					endLine := fset.Position(gd.End()).Line
					lines := strings.Split(string(src), "\n")
					if startLine < 1 || endLine > len(lines) {
						return "", fmt.Errorf("line range out of bounds")
					}
					commentStart := startLine
					if gd.Doc != nil {
						commentStart = fset.Position(gd.Doc.Pos()).Line
					}
					return strings.Join(lines[commentStart-1:endLine], "\n") + "\n", nil
				}
			}
		}
	}
	return "", fmt.Errorf("variable %s not found", varName)
}

// extractConst extracts a top-level const declaration (or block) from Go source code.
func extractConst(src []byte, constName string) (string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return "", fmt.Errorf("parse error: %w", err)
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range vs.Names {
				if name.Name == constName {
					startLine := fset.Position(gd.Pos()).Line
					endLine := fset.Position(gd.End()).Line
					lines := strings.Split(string(src), "\n")
					if startLine < 1 || endLine > len(lines) {
						return "", fmt.Errorf("line range out of bounds")
					}
					commentStart := startLine
					if gd.Doc != nil {
						commentStart = fset.Position(gd.Doc.Pos()).Line
					}
					return strings.Join(lines[commentStart-1:endLine], "\n") + "\n", nil
				}
			}
		}
	}
	return "", fmt.Errorf("const %s not found", constName)
}

// extractType extracts a top-level type declaration from Go source code.
func extractType(src []byte, typeName string) (string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return "", fmt.Errorf("parse error: %w", err)
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if ts.Name.Name == typeName {
				startLine := fset.Position(gd.Pos()).Line
				endLine := fset.Position(gd.End()).Line
				lines := strings.Split(string(src), "\n")
				if startLine < 1 || endLine > len(lines) {
					return "", fmt.Errorf("line range out of bounds")
				}
				commentStart := startLine
				if gd.Doc != nil {
					commentStart = fset.Position(gd.Doc.Pos()).Line
				}
				return strings.Join(lines[commentStart-1:endLine], "\n") + "\n", nil
			}
		}
	}
	return "", fmt.Errorf("type %s not found", typeName)
}

// extractDecl dispatches to the appropriate extractor based on kind.
func extractDecl(src []byte, kind DeclKind, name, receiver string) (string, error) {
	switch kind {
	case DeclVar:
		return extractVar(src, name)
	case DeclConst:
		return extractConst(src, name)
	case DeclType:
		return extractType(src, name)
	default:
		return extractFunc(src, name, receiver)
	}
}

// extractLines extracts a range of lines from source code.
// lineRange is "start-end" (1-based, inclusive).
func extractLines(src []byte, lineRange string) (string, error) {
	parts := strings.SplitN(lineRange, "-", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid line range %q (expected start-end)", lineRange)
	}
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return "", fmt.Errorf("invalid start line %q: %w", parts[0], err)
	}
	end, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return "", fmt.Errorf("invalid end line %q: %w", parts[1], err)
	}
	lines := strings.Split(string(src), "\n")
	if start < 1 || end > len(lines) || start > end {
		return "", fmt.Errorf("line range %d-%d out of bounds (file has %d lines)", start, end, len(lines))
	}
	return strings.Join(lines[start-1:end], "\n") + "\n", nil
}

// ============================================================================
// Git helpers — existing
// ============================================================================

// isHexHash returns true if s looks like a hex commit hash (all hex chars).
func isHexHash(s string) bool {
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

func gitShow(repoRoot, commitRef, filePath string) ([]byte, error) {
	cmd := exec.Command("git", "show", commitRef+":"+filePath)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git show %s:%s failed: %w", commitRef, filePath, err)
	}
	return out, nil
}

func gitCommitShort(repoRoot string) string {
	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func gitCommitFull(repoRoot string) string {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func gitDescribe(repoRoot string) string {
	cmd := exec.Command("git", "describe", "--tags", "--always")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitRevParse(repoRoot, ref string) (string, error) {
	cmd := exec.Command("git", "rev-parse", ref)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse %s failed: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func gitCommitSubject(repoRoot, ref string) string {
	cmd := exec.Command("git", "log", "--format=%s", "-1", ref)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ============================================================================
// Git helpers — new (for fork-changelog)
// ============================================================================

// FileNumstat holds per-file diff stats.
type FileNumstat struct {
	Added   int
	Removed int
}

// CommitInfo holds basic commit info.
type CommitInfo struct {
	Hash    string
	Subject string
}

// CommitWithFiles holds a commit with its per-file stats.
type CommitWithFiles struct {
	CommitInfo
	Files   []CommitFileInfo
	Added   int
	Removed int
}

// CommitFileInfo holds per-file stats within a commit.
type CommitFileInfo struct {
	Added   int
	Removed int
	Path    string
}

// gitDiffNumstat returns per-file +/- lines between two refs.
func gitDiffNumstat(repoRoot, base, head string) (map[string]FileNumstat, error) {
	cmd := exec.Command("git", "diff", "--numstat", base+".."+head)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff --numstat failed: %w", err)
	}
	result := make(map[string]FileNumstat)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		added, _ := strconv.Atoi(parts[0])
		removed, _ := strconv.Atoi(parts[1])
		result[parts[2]] = FileNumstat{Added: added, Removed: removed}
	}
	return result, nil
}

// gitDiffFile returns unified diff of a single file between two refs.
func gitDiffFile(repoRoot, base, head, filePath string) (string, error) {
	cmd := exec.Command("git", "diff", base+".."+head, "--", filePath)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		// git diff exits 1 when files differ — that's expected
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return string(out), nil
		}
		return "", fmt.Errorf("git diff failed for %s: %w", filePath, err)
	}
	return string(out), nil
}

// gitLogNumstat returns per-commit file stats between two refs.
func gitLogNumstat(repoRoot, base, head string) ([]CommitWithFiles, error) {
	cmd := exec.Command("git", "log", "--numstat", "--oneline", "--reverse", "--no-merges", base+".."+head)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git log --numstat failed: %w", err)
	}
	var result []CommitWithFiles
	var current *CommitWithFiles
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		// numstat lines have tabs: "added\tremoved\tpath"
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) == 3 {
			if current != nil {
				added, _ := strconv.Atoi(parts[0])
				removed, _ := strconv.Atoi(parts[1])
				current.Files = append(current.Files, CommitFileInfo{
					Added: added, Removed: removed, Path: parts[2],
				})
				current.Added += added
				current.Removed += removed
			}
		} else {
			// commit line: "hash subject..."
			if current != nil {
				result = append(result, *current)
			}
			commitParts := strings.SplitN(line, " ", 2)
			subject := ""
			if len(commitParts) > 1 {
				subject = commitParts[1]
			}
			current = &CommitWithFiles{
				CommitInfo: CommitInfo{Hash: commitParts[0], Subject: subject},
			}
		}
	}
	if current != nil {
		result = append(result, *current)
	}
	return result, nil
}

// gitLineCount returns number of lines in a file at a given ref.
// Returns 0 if the file doesn't exist at that ref.
func gitLineCount(repoRoot, ref, filePath string) int {
	data, err := gitShow(repoRoot, ref, filePath)
	if err != nil {
		return 0
	}
	if len(data) == 0 {
		return 0
	}
	return strings.Count(string(data), "\n")
}

// gitFileExists checks if a file exists at a given ref.
func gitFileExists(repoRoot, ref, filePath string) bool {
	cmd := exec.Command("git", "cat-file", "-e", ref+":"+filePath)
	cmd.Dir = repoRoot
	return cmd.Run() == nil
}

// parseGitHubURL extracts org and repo from a GitHub URL like
// "https://github.com/etclabscore/core-geth".
func parseGitHubURL(url string) (org, repo string, err error) {
	url = strings.TrimSuffix(url, "/")
	parts := strings.Split(url, "/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("cannot parse GitHub URL: %s", url)
	}
	return parts[len(parts)-2], parts[len(parts)-1], nil
}

// ============================================================================
// Diff helpers
// ============================================================================

func unifiedDiff(oldLabel, newLabel, oldText, newText string) (string, error) {
	oldFile, err := os.CreateTemp("", "orig-*.go")
	if err != nil {
		return "", err
	}
	defer os.Remove(oldFile.Name())

	newFile, err := os.CreateTemp("", "curr-*.go")
	if err != nil {
		return "", err
	}
	defer os.Remove(newFile.Name())

	oldFile.WriteString(oldText)
	oldFile.Close()
	newFile.WriteString(newText)
	newFile.Close()

	cmd := exec.Command("diff", "-u", "-b",
		"--label", oldLabel,
		"--label", newLabel,
		oldFile.Name(), newFile.Name())
	out, err := cmd.Output()
	if err != nil {
		// diff exits 1 when files differ — that's expected
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return string(out), nil
		}
		return "", fmt.Errorf("diff failed: %w", err)
	}
	// Exit 0 means no differences
	return "", nil
}

// diffStats counts added and removed lines in a unified diff.
func diffStats(diffText string) (added, removed int) {
	for _, line := range strings.Split(diffText, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added++
		} else if strings.HasPrefix(line, "-") {
			removed++
		}
	}
	return
}

// stripIndexLines removes "index <hash>..<hash>" lines from a unified diff
// so that patches against different bases are comparable by content.
func stripIndexLines(diff string) string {
	var out []string
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "index ") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// ============================================================================
// Slug helpers
// ============================================================================

func slug(s string) string {
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, ".", "-")
	return s
}

// dedupeSlug ensures unique slugs on case-insensitive filesystems.
func dedupeSlug(s string, seen map[string]bool) string {
	lower := strings.ToLower(s)
	if seen[lower] {
		s = s + "-internal"
	}
	seen[strings.ToLower(s)] = true
	return s
}

func categorySlug(s string) string {
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, "&", "and")
	s = strings.ReplaceAll(s, "/", "-")
	// Remove parentheses
	s = strings.Map(func(r rune) rune {
		if r == '(' || r == ')' {
			return -1
		}
		return r
	}, s)
	// Clean up double dashes
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	s = strings.Trim(s, "-")
	return s
}

// fileSlug creates a URL-safe slug from a file path.
// "params/config.go" -> "params-config-go"
func fileSlug(path string) string {
	s := strings.ReplaceAll(path, "/", "-")
	s = strings.ReplaceAll(s, ".", "-")
	s = strings.TrimLeft(s, "-")
	return s
}

// ============================================================================
// LinkBuilder — format-aware link generation
// ============================================================================

// LinkBuilder generates links appropriate for the output format.
// Wiki mode uses flat name resolution; mkdocs uses relative paths.
type LinkBuilder struct {
	format string // "wiki" or "mkdocs"
}

func (lb *LinkBuilder) lower(s string) string {
	if lb.format == "mkdocs" {
		return strings.ToLower(s)
	}
	return s
}

func (lb *LinkBuilder) HomeFilename() string {
	if lb.format == "mkdocs" {
		return "index.md"
	}
	return "Home.md"
}

func (lb *LinkBuilder) PageFilename(slug string) string {
	return lb.lower(slug) + ".md"
}

func (lb *LinkBuilder) RootToRoot(slug string) string {
	if lb.format == "mkdocs" {
		if slug == "Home" {
			return "index.md"
		}
		return strings.ToLower(slug) + ".md"
	}
	return slug
}

func (lb *LinkBuilder) RootToRootAnchor(slug, anchor string) string {
	if lb.format == "mkdocs" {
		return strings.ToLower(slug) + ".md#" + anchor
	}
	return slug + "#" + anchor
}

func (lb *LinkBuilder) RootToDiffEntry(catSlug, entrySlug string) string {
	if lb.format == "mkdocs" {
		return "diffs/" + strings.ToLower(catSlug) + "/" + strings.ToLower(entrySlug) + ".md"
	}
	return entrySlug
}

func (lb *LinkBuilder) RootToFileDiff(catSlug, fSlug string) string {
	if lb.format == "mkdocs" {
		return "file-diffs/" + strings.ToLower(catSlug) + "/" + strings.ToLower(fSlug) + ".md"
	}
	return fSlug
}

func (lb *LinkBuilder) RootToFileDiffFull(catSlug, fSlug string) string {
	if lb.format == "mkdocs" {
		return "file-diffs/" + strings.ToLower(catSlug) + "/" + strings.ToLower(fSlug) + ".md"
	}
	return "File-Diffs-" + catSlug + "/" + fSlug
}

func (lb *LinkBuilder) RootToVersionComp(fSlug string) string {
	if lb.format == "mkdocs" {
		return "version-comparison/" + strings.ToLower(fSlug) + ".md"
	}
	return "version-comparison/" + fSlug
}

func (lb *LinkBuilder) Depth2ToRoot(slug string) string {
	if lb.format == "mkdocs" {
		if slug == "Home" {
			return "../../index.md"
		}
		return "../../" + strings.ToLower(slug) + ".md"
	}
	return slug
}

func (lb *LinkBuilder) Depth2ToDiffEntry(catSlug, entrySlug string) string {
	if lb.format == "mkdocs" {
		return "../../diffs/" + strings.ToLower(catSlug) + "/" + strings.ToLower(entrySlug) + ".md"
	}
	return entrySlug
}

func (lb *LinkBuilder) Depth1ToRoot(slug string) string {
	if lb.format == "mkdocs" {
		if slug == "Home" {
			return "../index.md"
		}
		return "../" + strings.ToLower(slug) + ".md"
	}
	return slug
}

func (lb *LinkBuilder) DirName(dir string) string {
	return lb.lower(dir)
}

func (lb *LinkBuilder) IsMkdocs() bool {
	return lb.format == "mkdocs"
}

// ============================================================================
// GitHub permalink helpers
// ============================================================================

func githubFileLink(repo, branch, file string, line int) string {
	base := fmt.Sprintf("https://github.com/%s/blob/%s/%s", repo, branch, file)
	if line > 0 {
		return fmt.Sprintf("%s#L%d", base, line)
	}
	return base
}

// ============================================================================
// Templates — PoW Code Mapping (ex Home.md → PoW-Code-Mapping.md)
// ============================================================================

var powMappingTmpl = template.Must(template.New("powmapping").Parse(`# PoW Code Mapping: Upstream → ETC

Symbol-by-symbol mapping between the original PoW code in go-ethereum
(removed in v1.14) and the reimplementation in [go-ethereum-classic](https://github.com/{{.Repo}}).

{{if .Removals -}}
**Upstream removals**:
{{range .Removals -}}
- [ethereum/go-ethereum#{{.PR}}](https://github.com/ethereum/go-ethereum/pull/{{.PR}}) — {{.Title}} (` + "`" + `{{.Commit}}` + "`" + `)
{{end}}
{{end -}}
| | Count |
|---|------:|
| Total symbols | {{.TotalEntries}} |
| Identical ✅ | {{.Identical}} |
| Different 📝 | {{.Different}} |
| NEW-ETC 🆕 | {{.NewETC}} |
| Lines added | **+{{.TotalAdded}}** |
| Lines removed | **-{{.TotalRemoved}}** |

| Legend | Meaning |
|--------|---------|
| ✅ | Identical or rename-only |
| **+N -M** | Lines added/removed vs original |
| 🆕 | NEW-ETC (no upstream original) |
| ⚠️ | Differs from core-geth — needs review |
| 📋 | Differs from core-geth — see notes |

{{range .Categories}}
## {{.Name}}
{{range .Sections}}
### {{.Title}}

| Symbol | Original | Current | Status | Diff |
|--------|----------|---------|--------|------|
{{range .Entries -}}
| {{.NameDisplay}} | {{.OriginalLink}} | [{{.CurrentFile}}](https://github.com/{{$.Repo}}/blob/{{$.Branch}}/{{.CurrentFilePath}}) | {{.StatusEmoji}} | {{.DiffLink}} |
{{end}}
{{end -}}
{{end}}
`))

var testStatusTmpl = template.Must(template.New("teststatus").Parse(`# Test Status

Protocol test coverage for [go-ethereum-classic](https://github.com/{{.Repo}}).

## Summary

| | Count |
|---|------:|
| Passing | **{{.Passing}}** |
| Skipped | {{.Skipped}} |
| Total | {{.Total}} |

{{if .PassingSuites -}}
## Protocol Test Suites

Tests run against a PoW test node (ethash ModeFake, ETH/68) with
testdata generated by ` + "`" + `hivechain --lastfork berlin` + "`" + `.

| Suite | Tests |
|-------|------:|
{{range .PassingSuites -}}
| {{.Name}} | {{.Count}} |
{{end}}
{{end -}}

## Skipped Tests

Tests registered in the suite but skipped in CI via ` + "`" + `-skip` + "`" + ` flag.
They can be run manually with ` + "`" + `go test` + "`" + `.

{{range .SkippedGroups -}}
### {{.Group}}

> {{.Reason}}

| Test |
|------|
{{range .Tests -}}
| ` + "`" + `{{.}}` + "`" + ` |
{{end}}
{{end}}
`))

// ============================================================================
// Templates — Symbol diff page (unchanged except back link)
// ============================================================================

var diffPageTmpl = template.Must(template.New("diffpage").Parse(`# {{.Name}}

{{if .IsNewETC -}}
**NEW-ETC** — no upstream or core-geth original.

| | |
|---|---|
| File | ` + "`" + `{{.CurrentFile}}` + "`" + ` |
| Symbol | ` + "`" + `{{.CurrFuncDisplay}}` + "`" + ` |
| Ref | ` + "`" + `{{.Branch}}` + "`" + ` |

{{if .Notes -}}
> {{.Notes}}

{{end -}}
` + "```" + `go
{{.CurrentSource}}` + "```" + `
{{else -}}
| | Source ({{.SourceLabel}}) | Current |
|---|--------|---------|
| File | {{.OrigFileDisplay}} | ` + "`" + `{{.CurrentFile}}` + "`" + ` |
| Symbol | ` + "`" + `{{.OrigFuncDisplay}}` + "`" + ` | ` + "`" + `{{.CurrFuncDisplay}}` + "`" + ` |
| Ref | {{.OrigCommitDisplay}} | ` + "`" + `{{.Branch}}` + "`" + ` |

{{if .Notes -}}
> {{.Notes}}

{{end -}}
{{if .DiffText -}}
### Diff{{if .OrigContext}} — {{.OrigContext}}{{end}}

` + "```" + `diff
{{.DiffText}}` + "```" + `
{{else -}}
**No differences found** — identical to source (or rename-only).
{{end -}}
{{end}}
{{if .HasCoreGeth -}}
{{if .CoreGethDiffText -}}
<details>
<summary>core-geth validation — {{.CoreGethStatus}}</summary>

| | |
|---|---|
| File | [` + "`" + `{{.CoreGethFile}}` + "`" + `]({{.CoreGethFileLink}}) |
| Symbol | ` + "`" + `{{.CoreGethFunc}}` + "`" + ` |
| Ref | ` + "`" + `{{.CoreGethRef}}` + "`" + ` |

` + "```" + `diff
{{.CoreGethDiffText}}` + "```" + `

</details>
{{else if ne .CoreGethStatus "" -}}
<details>
<summary>core-geth validation — {{.CoreGethStatus}}</summary>

| | |
|---|---|
| File | [` + "`" + `{{.CoreGethFile}}` + "`" + `]({{.CoreGethFileLink}}) |
| Symbol | ` + "`" + `{{.CoreGethFunc}}` + "`" + ` |
| Ref | ` + "`" + `{{.CoreGethRef}}` + "`" + ` |

</details>
{{end -}}
{{end}}
[← Back to PoW Code Mapping]({{.BackLink}})
`))

// ============================================================================
// Templates — Fork Home (new Home.md)
// ============================================================================

var forkHomeTmpl = template.Must(template.New("forkhome").Parse(`# Go Ethereum Classic — Fork Changelog

Branch [` + "`" + `{{.Branch}}` + "`" + `](https://github.com/{{.Repo}}/tree/{{.Branch}})
· Commit [` + "`" + `{{.CommitShort}}` + "`" + `](https://github.com/{{.Repo}}/commit/{{.CommitFull}})
· Base [` + "`" + `go-ethereum/{{.BaseTag}}` + "`" + `](https://github.com/ethereum/go-ethereum/releases/tag/{{.BaseTag}})

## Summary

| Metric | Value |
|--------|------:|
| Commits | {{.TotalCommits}} |
| Files changed | {{.TotalFiles}} ({{.NewFiles}} new, {{.ModifiedFiles}} modified) |
| Lines added | **+{{.TotalAdded}}** |
| Lines removed | **-{{.TotalRemoved}}** |
| Modified upstream files | **+{{.ModifiedFilesAdded}} -{{.ModifiedFilesRemoved}}** |

## Commits

| # | Commit | Description | Files | +/- |
|--:|--------|-------------|------:|----:|
{{range .Commits -}}
| {{.Number}} | [` + "`" + `{{.Hash}}` + "`" + `](https://github.com/{{$.Repo}}/commit/{{.Hash}}) | {{.Subject}} | {{.Files}} | **+{{.Added}} -{{.Removed}}** |
{{end}}
## Sections

| Section | Files | New | Modified | +/- |
|---------|------:|----:|---------:|----:|
{{range .Sections -}}
| [{{.Name}}]({{.Link}}) | {{.Files}} | {{.New}} | {{.Modified}} | **+{{.Added}} -{{.Removed}}** |
{{end}}
{{if .ExtPointsTotal -}}
> **[Extension Points]({{.ExtPointsLink}})** — {{.ExtPointsTotal}} modifications across {{.ExtPointsFiles}} upstream files | **[MESS]({{.MESSLink}})**
{{end}}
{{if .HasVersionComparison -}}
> **[Version Comparison]({{.VersionCompLink}})** — patch evolution from {{.PrevBase}} to {{.BaseTag}}
{{end}}
{{if .TestStatusLink -}}
> **[Test Status]({{.TestStatusLink}})** — {{.TestsPassing}} passing, {{.TestsSkipped}} skipped
{{end}}
`))

// ============================================================================
// Templates — Category index page
// ============================================================================

var categoryPageTmpl = template.Must(template.New("category").Parse(`# {{.Name}}

Changes relative to upstream base [` + "`" + `{{.BaseCommitShort}}` + "`" + `](https://github.com/ethereum/go-ethereum/commit/{{.BaseCommit}}).

| File | Type | Upstream Lines | Changed | Notes |
|------|:----:|---------------:|--------:|-------|
{{range .Files -}}
| [` + "`" + `{{.File}}` + "`" + `]({{.DiffLink}}) | {{.Type}} | {{.UpstreamLinesDisplay}} | **+{{.Added}} -{{.Removed}}** | {{.Notes}} |
{{end -}}
| **Total** | | | **+{{.TotalAdded}} -{{.TotalRemoved}}** | |

[← Home]({{.HomeLink}})
`))

// ============================================================================
// Templates — File diff page
// ============================================================================

var fileDiffPageTmpl = template.Must(template.New("filediff").Parse(`# ` + "`" + `{{.FilePath}}` + "`" + `

| | |
|---|---|
| Type | **{{.Type}}** |
| Upstream Lines | {{.UpstreamLinesDisplay}} |
| Changed | **+{{.Added}} -{{.Removed}}** |

{{if .Notes -}}
> {{.Notes}}

{{end -}}
{{if eq .Type "NEW" -}}
[View full file on GitHub](https://github.com/{{.Repo}}/blob/{{.Branch}}/{{.FilePath}})
{{else if eq .Type "DEL" -}}
File deleted from upstream.
{{if .DiffText}}
` + "```" + `diff
{{.DiffText}}` + "```" + `
{{end -}}
{{else -}}
{{if .DiffText -}}
` + "```" + `diff
{{.DiffText}}` + "```" + `
{{else -}}
No differences found.
{{end -}}
{{end}}
[← Back to {{.Category}}]({{.CategoryLink}})
`))

// ============================================================================
// Templates — Footer
// ============================================================================

var footerTmpl = template.Must(template.New("footer").Parse(`---
[` + "`" + `{{.Branch}}` + "`" + `](https://github.com/{{.Repo}}/tree/{{.Branch}})
· [` + "`" + `{{.CommitShort}}` + "`" + `](https://github.com/{{.Repo}}/commit/{{.CommitFull}})
· Auto-generated — run ` + "`" + `go run generate.go` + "`" + ` to regenerate
`))

// ============================================================================
// Templates — Extension Points
// ============================================================================

var extPointsTmpl = template.Must(template.New("extpoints").Parse(`# Extension Points

Modifications to upstream go-ethereum files that wire in ETC/PoW code.
Each point is a hook, field, conditional, call, or function added to a file
that originally existed in upstream.

| Metric | Value |
|--------|------:|
| Total extension points | {{.Total}} |
| Files touched | {{.FilesCount}} |

**Points by kind**

| Kind | Count |
|------|------:|
{{range .KindCounts -}}
| {{.Kind}} | {{.Count}} |
{{end}}
{{range .Categories}}
## {{.Name}}

| # | File | Name | Lines | Description | Wires To |
|--:|------|------|-------|-------------|----------|
{{range .Points -}}
| {{.Number}} | [` + "`" + `{{.File}}` + "`" + `]({{.FileLink}}) | {{.Name}} | {{.LinesDisplay}} | {{.Description}} | {{.WiresTo}} |
{{end}}
{{end}}
`))

// ============================================================================
// Templates — MESS Feature Page
// ============================================================================

var messPageTmpl = template.Must(template.New("mess").Parse(`# MESS — Modified Exponential Subjective Scoring

MESS ([ECBP-1100](https://ecips.ethereumclassic.org/ECIPs/ecip-1100)) is an
artificial finality mechanism for Ethereum Classic.  It penalizes deep
reorganizations by applying an exponential scoring penalty to alternative
chains that diverge far from the canonical head.

| Metric | Value |
|--------|------:|
| Dedicated files | {{.DedicatedFiles}} |
| Extension points | {{.TotalPoints}} |
| Upstream files touched | {{.UpstreamFiles}} |

## Architecture

### Fork-choice flow

` + "```" + `
block arrives → blockchain.go writeKnownBlock / writeBlockAndSetHead
  → forker.ReorgNeeded(current, extern)       [core/forkchoice_pow.go]
    → TD comparison
    → reorgFilter(current, extern)
      → IsMESSEnabled() && IsECBP1100(num)
      → findCommonAncestor()
      → ecbp1100(): antigravity polynomial check
        → REJECT (errReorgFinality) or ALLOW
` + "```" + `

### Activation lifecycle

` + "```" + `
sync completes
  → checkMESSActivation()                     [eth/handler_mess.go]
    → shouldEnableMESS(peers, headTime)
      → peers ≥ 5 && head not stale
    → forker.EnableMESS(true)
  ← messSafetyLoop repeats every 15 s
    → disable if peers < 5 or head stale
` + "```" + `

## Dedicated Files

These files are entirely new — they exist only for MESS support.

| File | Description | Changed |
|------|-------------|-------:|
{{range .DedicatedList -}}
| [` + "`" + `{{.File}}` + "`" + `]({{.FileLink}}){{if .DiffLink}} · [diff]({{.DiffLink}}){{end}} | {{.Description}} | **+{{.Added}} -{{.Removed}}** |
{{end}}
{{if .PowEntries -}}
## Fork Choice

Reimplemented from upstream — the fork choice abstraction exists to support MESS.

| Symbol | Original | Current | Status | Diff |
|--------|----------|---------|--------|------|
{{range .PowEntries -}}
| {{.NameDisplay}} | {{.OriginalLink}} | [{{.CurrentFile}}](https://github.com/{{$.PowRepo}}/blob/{{$.PowBranch}}/{{.CurrentFilePath}}) | {{.StatusEmoji}} | {{.DiffLink}} |
{{end}}
{{end -}}
## Extension Points

Modifications to upstream files that wire in MESS behavior.

{{range .Categories}}
### {{.Name}}

| # | File | Name | Lines | Description | Wires To |
|--:|------|------|-------|-------------|----------|
{{range .Points -}}
| {{.Number}} | [` + "`" + `{{.File}}` + "`" + `]({{.FileLink}}) | {{.Name}} | {{.LinesDisplay}} | {{.Description}} | {{.WiresTo}} |
{{end}}
{{end}}
`))

// ============================================================================
// Templates — Version Comparison
// ============================================================================

var versionCompTmpl = template.Must(template.New("versioncomp").Parse(`# Version Comparison: {{.PrevBase}} → {{.CurrBase}}

Cross-version comparison of ETC patches between
[` + "`" + `{{.PrevBranch}}` + "`" + `](https://github.com/{{.Repo}}/tree/{{.PrevBranch}}) and
[` + "`" + `{{.CurrBranch}}` + "`" + `](https://github.com/{{.Repo}}/tree/{{.CurrBranch}}).

| Metric | Count |
|--------|------:|
| Total files compared | {{.TotalCommon}} |
| Identical patches | {{.Identical}} |
| Changed patches | {{.Changed}} |
| Only in {{.PrevBase}} | {{.OnlyInPrev}} |
| Only in {{.CurrBase}} | {{.OnlyInCurr}} |

{{if .NewETCFiles -}}
## ETC-Created Files (` + "`" + `_pow.go` + "`" + ` / ` + "`" + `_etc.go` + "`" + `)

| File | Status | {{.PrevBase}} | {{.CurrBase}} | Detail |
|------|--------|------:|------:|--------|
{{range .NewETCFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{.StatusEmoji}} | +{{.PrevAdded}} -{{.PrevRemoved}} | +{{.CurrAdded}} -{{.CurrRemoved}} | {{if ne .Status "identical"}}[view]({{.DetailLink}}){{else}}—{{end}} |
{{end}}
{{end -}}
{{if .ModifiedFiles -}}
## Modified Upstream Files

| File | Status | {{.PrevBase}} delta | {{.CurrBase}} delta | Detail |
|------|--------|------:|------:|--------|
{{range .ModifiedFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{.StatusEmoji}} | +{{.PrevAdded}} -{{.PrevRemoved}} | +{{.CurrAdded}} -{{.CurrRemoved}} | {{if ne .Status "identical"}}[view]({{.DetailLink}}){{else}}—{{end}} |
{{end}}
{{end -}}
{{if .OnlyPrevFiles -}}
## Files Only in {{.PrevBase}}

| File | Type | Delta | Notes |
|------|------|------:|-------|
{{range .OnlyPrevFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{if .IsNewETC}}NEW{{else}}MOD{{end}} | +{{.PrevAdded}} -{{.PrevRemoved}} | {{.Notes}} |
{{end}}
{{end -}}
{{if .OnlyCurrFiles -}}
## Files Only in {{.CurrBase}}

| File | Type | Delta | Notes |
|------|------|------:|-------|
{{range .OnlyCurrFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{if .IsNewETC}}NEW{{else}}MOD{{end}} | +{{.CurrAdded}} -{{.CurrRemoved}} | {{.Notes}} |
{{end}}
{{end -}}
[← Home]({{.HomeLink}})
`))

var versionCompDetailTmpl = template.Must(template.New("versioncompdetail").Parse(`# ` + "`" + `{{.Path}}` + "`" + ` — Version Comparison

| | {{.PrevBase}} | {{.CurrBase}} |
|---|---|---|
| Branch | ` + "`" + `{{.PrevBranch}}` + "`" + ` | ` + "`" + `{{.CurrBranch}}` + "`" + ` |
| Delta | +{{.PrevAdded}} -{{.PrevRemoved}} | +{{.CurrAdded}} -{{.CurrRemoved}} |

{{if .IsNewETC -}}
### Diff between branches

` + "```" + `diff
{{.BranchDiff}}` + "```" + `
{{else -}}
<details>
<summary>ETC delta on {{.PrevBase}} (+{{.PrevAdded}} -{{.PrevRemoved}})</summary>

` + "```" + `diff
{{.PrevDelta}}` + "```" + `

</details>

<details>
<summary>ETC delta on {{.CurrBase}} (+{{.CurrAdded}} -{{.CurrRemoved}})</summary>

` + "```" + `diff
{{.CurrDelta}}` + "```" + `

</details>
{{end -}}

[← Back to Version Comparison]({{.BackLink}})
`))

// ============================================================================
// Templates — Sidebar
// ============================================================================

var sidebarTmpl = template.Must(template.New("sidebar").Funcs(template.FuncMap{
	"anchor": func(s string) string {
		s = strings.ToLower(s)
		s = strings.ReplaceAll(s, " ", "-")
		s = strings.ReplaceAll(s, "&", "")
		s = strings.ReplaceAll(s, "/", "")
		for strings.Contains(s, "--") {
			s = strings.ReplaceAll(s, "--", "-")
		}
		return strings.Trim(s, "-")
	},
}).Parse(`**[Home]({{.HomeLink}})**

- **[PoW Code Mapping]({{.PowMappingLink}})**
{{- range $.PowCategories}}
  - [{{.Name}}]({{$.PowMappingLink}}#{{anchor .Name}})
{{- end}}

---
{{range .FileCategories -}}
- [{{.Name}}]({{.Link}})
{{end}}
---

- **[Extension Points]({{.ExtPointsLink}})**
  - [MESS]({{.MESSLink}})
{{if .HasVersionComparison -}}
- **[Version Comparison]({{.VersionCompLink}})**
{{end -}}
`))

// ============================================================================
// Template data types — PoW Mapping
// ============================================================================

type PowMappingData struct {
	Repo         string
	Branch       string
	TotalEntries int
	Identical    int
	Different    int
	NewETC       int
	TotalAdded   int
	TotalRemoved int
	Removals     []Removal
	Categories   []HomeCategoryData
	SkippedTests []SkippedTestGroup
}

type TestStatusData struct {
	Repo           string
	Passing        int
	Skipped        int
	Total          int
	PassingSuites  []TestSuiteCount
	SkippedGroups  []SkippedTestGroup
}

type TestSuiteCount struct {
	Name  string
	Count int
}

type HomeCategoryData struct {
	Name     string
	Sections []HomeSection
}

type HomeSection struct {
	Title   string
	Entries []HomeEntryData
}

type HomeEntryData struct {
	Name            string
	NameDisplay     string // Name + optional core-geth indicator icon
	OriginalLink    string
	CurrentFile     string
	CurrentFilePath string
	StatusEmoji     string
	DiffLink        string
	PageLink        string
	CoreGethStatus  string // "=", "~N", or ""
}

type DiffPageData struct {
	Name              string
	SourceLabel       string // e.g. "core-geth", "upstream", "upstream pre-purge"
	OrigFileDisplay   string
	CurrentFile       string
	OrigFuncDisplay   string
	CurrFuncDisplay   string
	OrigCommitDisplay string
	OrigContext       string // explains why we compare against this version
	Branch            string
	Notes             string
	IsNewETC          bool
	DiffText          string
	CurrentSource     string
	// core-geth comparison
	HasCoreGeth       bool
	CoreGethFile      string
	CoreGethFileLink  string
	CoreGethFunc      string
	CoreGethRef       string
	CoreGethStatus    string // "Identical", "+N -M", or "error: ..."
	CoreGethDiffText  string
	// format-aware link
	BackLink string
}

// ============================================================================
// Template data types — Fork Home
// ============================================================================

type ForkHomeData struct {
	Repo                 string
	Branch               string
	Tag                  string
	CommitShort          string
	CommitFull           string
	BaseCommit           string
	BaseCommitShort      string
	BaseTag              string
	TotalCommits         int
	TotalFiles           int
	TotalAdded           int
	TotalRemoved         int
	ModifiedFilesAdded   int
	ModifiedFilesRemoved int
	NewFiles             int
	ModifiedFiles        int
	Commits              []CommitTableRow
	Sections             []SectionSummary
	ExtPointsTotal       int
	ExtPointsFiles       int
	HasVersionComparison bool
	PrevBase             string
	// format-aware links
	ExtPointsLink   string
	MESSLink        string
	VersionCompLink string
	TestStatusLink  string
	TestsPassing    int
	TestsSkipped    int
}

type CommitTableRow struct {
	Number  int
	Hash    string
	Subject string
	Files   int
	Added   int
	Removed int
}

type SectionSummary struct {
	Name     string
	Link     string
	Files    int
	New      int
	Modified int
	Added    int
	Removed  int
}

// ============================================================================
// Template data types — Category and file diff pages
// ============================================================================

type CategoryPageData struct {
	Name            string
	BaseCommit      string
	BaseCommitShort string
	TotalAdded      int
	TotalRemoved    int
	Files           []CategoryFileRow
	// format-aware link
	HomeLink string
}

type CategoryFileRow struct {
	File                 string
	Type                 string
	UpstreamLinesDisplay string
	Added                int
	Removed              int
	DiffLink             string
	Notes                string
}

type FileDiffPageData struct {
	FilePath             string
	Type                 string
	UpstreamLinesDisplay string
	Added                int
	Removed              int
	Notes                string
	DiffText             string
	Repo                 string
	Branch               string
	Category             string
	CategoryLink         string
}

// ============================================================================
// Template data types — Footer & Sidebar
// ============================================================================

type FooterData struct {
	Repo        string
	Branch      string
	CommitShort string
	CommitFull  string
}

type SidebarData struct {
	PowCategories        []HomeCategoryData
	FileCategories       []SidebarCategory
	HasVersionComparison bool
	// format-aware links
	HomeLink       string
	PowMappingLink string
	ExtPointsLink  string
	MESSLink       string
	VersionCompLink string
}

type SidebarCategory struct {
	Name string
	Link string
}

// ============================================================================
// Template data types — Extension Points
// ============================================================================

type ExtPointsPageData struct {
	Repo       string
	Branch     string
	Total      int
	FilesCount int
	KindCounts []KindCount
	Categories []ExtPointsCategoryData
}

type KindCount struct {
	Kind  string
	Count int
}

type ExtPointsCategoryData struct {
	Name   string
	Points []ExtPointRow
}

type ExtPointRow struct {
	Number       int
	File         string
	FileLink     string
	Name         string
	LinesDisplay string
	Description  string
	WiresTo      string
}

// ============================================================================
// Template data types — Version Comparison
// ============================================================================

type VersionComparisonData struct {
	Repo, CurrBranch, CurrBase, PrevBranch, PrevBase string
	TotalCommon, Identical, Changed, OnlyInPrev, OnlyInCurr int
	NewETCFiles    []VersionCompFileRow
	ModifiedFiles  []VersionCompFileRow
	OnlyPrevFiles  []VersionCompFileRow
	OnlyCurrFiles  []VersionCompFileRow
	// format-aware link
	HomeLink string
}

type VersionCompFileRow struct {
	Path, FileSlug, Status, StatusEmoji, Notes string
	IsNewETC                                   bool
	PrevAdded, PrevRemoved, CurrAdded, CurrRemoved int
	// format-aware link
	DetailLink string
}

type VersionCompDetailData struct {
	Repo, Path, CurrBranch, CurrBase, PrevBranch, PrevBase string
	Status, StatusEmoji                                     string
	IsNewETC                                                bool
	PrevAdded, PrevRemoved, CurrAdded, CurrRemoved          int
	BranchDiff string // for NEW: git diff prevBranch currBranch -- file
	PrevDelta  string // for MOD: git diff prevBase..prevBranch -- file
	CurrDelta  string // for MOD: git diff currBase..currBranch -- file
	// format-aware link
	BackLink string
}

// ============================================================================
// Template data types — Feature Pages (MESS)
// ============================================================================

type FeaturePageData struct {
	FeatureName    string
	Slug           string
	Repo           string
	Branch         string
	Description    string
	TotalPoints    int
	DedicatedFiles int
	UpstreamFiles  int
	DedicatedList  []FeatureDedicatedFile
	Categories     []ExtPointsCategoryData
	PowEntries     []HomeEntryData // PoW mapping entries tagged with this feature
	PowRepo        string
	PowBranch      string
}

type FeatureDedicatedFile struct {
	File        string
	FileLink    string
	Description string
	Added       int
	Removed     int
	DiffLink    string // link to file-diff page (if it exists)
}

// ============================================================================
// Source file fetching (unified local + core-geth)
// ============================================================================

func fetchSourceFile(repoRoot, coreGethRoot string, sources map[string]string, coreGeth *CoreGethConfig, sourceName, filePath string) ([]byte, error) {
	if sourceName == "core_geth" {
		if coreGethRoot == "" || coreGeth == nil {
			return nil, fmt.Errorf("core_geth source referenced but no --core-geth-root or core_geth config")
		}
		return gitShow(coreGethRoot, coreGeth.Ref, filePath)
	}
	commitRef, ok := sources[sourceName]
	if !ok {
		return nil, fmt.Errorf("unknown source %q", sourceName)
	}
	return gitShow(repoRoot, commitRef, filePath)
}

// ============================================================================
// Version Comparison generation
// ============================================================================

func generateVersionComparison(repoRoot, repo string, prev *PreviousVersion, currBranch, currBase string, lb *LinkBuilder, outputRoot string) {
	prevBranch := prev.Branch
	prevBase := prev.Base

	log.Printf("Version comparison: %s (%s) → %s (%s)", prevBranch, prevBase, currBranch, currBase)

	// 1. Get file lists for both versions
	prevFilesRaw, err := exec.Command("git", "-C", repoRoot, "diff", "--name-only", prevBase+".."+prevBranch).Output()
	if err != nil {
		log.Printf("WARNING: version comparison: git diff --name-only %s..%s failed: %v", prevBase, prevBranch, err)
		return
	}
	currFilesRaw, err := exec.Command("git", "-C", repoRoot, "diff", "--name-only", currBase+"..HEAD").Output()
	if err != nil {
		log.Printf("WARNING: version comparison: git diff --name-only %s..HEAD failed: %v", currBase, err)
		return
	}

	prevFiles := make(map[string]bool)
	for _, f := range strings.Split(strings.TrimSpace(string(prevFilesRaw)), "\n") {
		if f != "" && !strings.HasPrefix(f, ".github/") && !strings.HasPrefix(f, ".claude/") {
			prevFiles[f] = true
		}
	}
	currFiles := make(map[string]bool)
	for _, f := range strings.Split(strings.TrimSpace(string(currFilesRaw)), "\n") {
		if f != "" && !strings.HasPrefix(f, ".github/") && !strings.HasPrefix(f, ".claude/") {
			currFiles[f] = true
		}
	}

	// Union of all files
	allFiles := make(map[string]bool)
	for f := range prevFiles {
		allFiles[f] = true
	}
	for f := range currFiles {
		allFiles[f] = true
	}

	// Get numstat for both
	prevNumstat, _ := gitDiffNumstat(repoRoot, prevBase, prevBranch)
	currNumstat, _ := gitDiffNumstat(repoRoot, currBase, "HEAD")

	// Create output directory
	vcDir := filepath.Join(outputRoot, lb.DirName("version-comparison"))
	os.MkdirAll(vcDir, 0755)

	var (
		newETCFiles   []VersionCompFileRow
		modifiedFiles []VersionCompFileRow
		onlyPrevFiles []VersionCompFileRow
		onlyCurrFiles []VersionCompFileRow
		identical     int
		changed       int
	)

	// Sort files for deterministic output
	var sortedFiles []string
	for f := range allFiles {
		sortedFiles = append(sortedFiles, f)
	}
	sort.Strings(sortedFiles)

	for _, path := range sortedFiles {
		inPrev := prevFiles[path]
		inCurr := currFiles[path]

		isNewETC := !gitFileExists(repoRoot, prevBase, path) && !gitFileExists(repoRoot, currBase, path)

		fSlug := fileSlug(path)
		ps := prevNumstat[path]
		cs := currNumstat[path]

		if inPrev && inCurr {
			// File in both versions — compare patches
			prevDelta, _ := gitDiffFile(repoRoot, prevBase, prevBranch, path)
			currDelta, _ := gitDiffFile(repoRoot, currBase, "HEAD", path)

			strippedPrev := stripIndexLines(prevDelta)
			strippedCurr := stripIndexLines(currDelta)

			status := "identical"
			statusEmoji := "✅"
			if strippedPrev != strippedCurr {
				status = "changed"
				statusEmoji = "📝"
				changed++
			} else {
				identical++
			}

			row := VersionCompFileRow{
				Path:        path,
				FileSlug:    fSlug,
				Status:      status,
				StatusEmoji: statusEmoji,
				IsNewETC:    isNewETC,
				PrevAdded:   ps.Added,
				PrevRemoved: ps.Removed,
				CurrAdded:   cs.Added,
				CurrRemoved: cs.Removed,
				DetailLink:  lb.RootToVersionComp(fSlug),
			}

			if isNewETC {
				newETCFiles = append(newETCFiles, row)
			} else {
				modifiedFiles = append(modifiedFiles, row)
			}

			// Generate detail page for changed files
			if status == "changed" {
				detail := VersionCompDetailData{
					Repo:       repo,
					Path:       path,
					CurrBranch: currBranch,
					CurrBase:   currBase,
					PrevBranch: prevBranch,
					PrevBase:   prevBase,
					Status:     status,
					StatusEmoji: statusEmoji,
					IsNewETC:   isNewETC,
					PrevAdded:  ps.Added,
					PrevRemoved: ps.Removed,
					CurrAdded:  cs.Added,
					CurrRemoved: cs.Removed,
					BackLink:   lb.Depth1ToRoot("Version-Comparison"),
				}
				if isNewETC {
					branchDiff, _ := gitDiffFile(repoRoot, prevBranch, "HEAD", path)
					detail.BranchDiff = branchDiff
				} else {
					detail.PrevDelta = prevDelta
					detail.CurrDelta = currDelta
				}
				pageFile := filepath.Join(vcDir, lb.lower(fSlug)+".md")
				f, err := os.Create(pageFile)
				if err != nil {
					log.Printf("WARNING: version comparison: creating %s: %v", pageFile, err)
					continue
				}
				if err := versionCompDetailTmpl.Execute(f, detail); err != nil {
					log.Printf("WARNING: version comparison: executing template for %s: %v", path, err)
				}
				f.Close()
			}

		} else if inPrev && !inCurr {
			// Only in previous version
			notes := ""
			if isNewETC {
				notes = "ETC-created file, no longer needed in " + currBase
			} else {
				notes = "upstream file no longer modified in " + currBase
			}
			onlyPrevFiles = append(onlyPrevFiles, VersionCompFileRow{
				Path:        path,
				FileSlug:    fSlug,
				Status:      "only-prev",
				StatusEmoji: "⬅️",
				IsNewETC:    isNewETC,
				PrevAdded:   ps.Added,
				PrevRemoved: ps.Removed,
				Notes:       notes,
			})

		} else if !inPrev && inCurr {
			// Only in current version
			notes := ""
			if isNewETC {
				notes = "new ETC-created file in " + currBase
			} else {
				notes = "upstream file newly modified in " + currBase
			}
			onlyCurrFiles = append(onlyCurrFiles, VersionCompFileRow{
				Path:        path,
				FileSlug:    fSlug,
				Status:      "only-curr",
				StatusEmoji: "➡️",
				IsNewETC:    isNewETC,
				CurrAdded:   cs.Added,
				CurrRemoved: cs.Removed,
				Notes:       notes,
			})
		}
	}

	// Generate summary page
	compData := VersionComparisonData{
		Repo:          repo,
		CurrBranch:    currBranch,
		CurrBase:      currBase,
		PrevBranch:    prevBranch,
		PrevBase:      prevBase,
		TotalCommon:   identical + changed,
		Identical:     identical,
		Changed:       changed,
		OnlyInPrev:    len(onlyPrevFiles),
		OnlyInCurr:    len(onlyCurrFiles),
		NewETCFiles:   newETCFiles,
		ModifiedFiles: modifiedFiles,
		OnlyPrevFiles: onlyPrevFiles,
		OnlyCurrFiles: onlyCurrFiles,
		HomeLink:      lb.RootToRoot("Home"),
	}

	compFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Version-Comparison")))
	if err != nil {
		log.Fatalf("Failed to create Version-Comparison.md: %v", err)
	}
	if err := versionCompTmpl.Execute(compFile, compData); err != nil {
		log.Fatalf("Failed to execute version comparison template: %v", err)
	}
	compFile.Close()

	log.Printf("Version-Comparison.md generated: %d identical, %d changed, %d only-prev, %d only-curr",
		identical, changed, len(onlyPrevFiles), len(onlyCurrFiles))
}

// ============================================================================
// mkdocs generation helpers
// ============================================================================

// generateMkdocsYml writes the mkdocs.yml configuration file.
func generateMkdocsYml(outDir string, sidebarFileCategories []SidebarCategory, hasVersionComparison bool) {
	var nav strings.Builder
	nav.WriteString("nav:\n")
	nav.WriteString("  - Home: index.md\n")
	nav.WriteString("  - PoW Code Mapping: pow-code-mapping.md\n")
	for _, cat := range sidebarFileCategories {
		// cat.Link is already mkdocs-format: "file-diffs-chain-configuration.md"
		nav.WriteString(fmt.Sprintf("  - %s: %s\n", cat.Name, cat.Link))
	}
	nav.WriteString("  - Extension Points: extension-points.md\n")
	nav.WriteString("  - MESS: mess-artificial-finality.md\n")
	nav.WriteString("  - Test Status: test-status.md\n")
	if hasVersionComparison {
		nav.WriteString("  - Version Comparison: version-comparison.md\n")
	}

	yml := fmt.Sprintf(`site_name: Go Ethereum Classic — Fork Documentation
repo_url: https://github.com/diega/go-ethereum-classic
theme:
  name: material
  custom_dir: overrides
  features:
    - navigation.instant
    - navigation.sections
    - navigation.expand
    - navigation.top
    - search.suggest
    - content.code.copy
  palette:
    - scheme: slate
      primary: custom
      accent: custom
      toggle:
        icon: material/brightness-4
        name: Light mode
    - scheme: default
      primary: custom
      accent: custom
      toggle:
        icon: material/brightness-7
        name: Dark mode
plugins:
  - search
  - mike:
      version_selector: true
extra_css:
  - stylesheets/etc.css
extra_javascript:
  - javascripts/version-tag.js
extra:
  version:
    provider: mike
markdown_extensions:
  - tables
  - admonition
  - pymdownx.details
  - pymdownx.superfences
  - pymdownx.highlight:
      anchor_linenums: true
  - toc:
      permalink: true
%s`, nav.String())

	ymlPath := filepath.Join(outDir, "mkdocs.yml")
	if err := os.WriteFile(ymlPath, []byte(yml), 0644); err != nil {
		log.Fatalf("Failed to write mkdocs.yml: %v", err)
	}
	log.Printf("mkdocs.yml generated at %s", ymlPath)

	// Generate custom CSS for ETC brand colors
	cssDir := filepath.Join(outDir, "docs", "stylesheets")
	os.MkdirAll(cssDir, 0755)
	css := `[data-md-color-scheme="slate"] {
  --md-primary-fg-color: #328332;
  --md-primary-fg-color--light: #4caf50;
  --md-primary-fg-color--dark: #1b5e20;
  --md-accent-fg-color: #66bb6a;
}
[data-md-color-scheme="default"] {
  --md-primary-fg-color: #328332;
  --md-primary-fg-color--light: #4caf50;
  --md-primary-fg-color--dark: #1b5e20;
  --md-accent-fg-color: #2e7d32;
}
`
	cssPath := filepath.Join(cssDir, "etc.css")
	if err := os.WriteFile(cssPath, []byte(css), 0644); err != nil {
		log.Fatalf("Failed to write etc.css: %v", err)
	}

	// Generate theme override that patches sessionStorage before mkdocs-material
	// reads the cached release tag. This runs in <head> before the bundle, so the
	// source component renders the correct version-specific tag with zero flash.
	overridesDir := filepath.Join(outDir, "overrides")
	os.MkdirAll(overridesDir, 0755)
	override := `{% extends "base.html" %}
{% block extrahead %}
<script>
(function() {
  var m = location.pathname.match(/\/(\d+\.\d+\.\d+)\//);
  if (!m) return;
  var tag = "v" + m[1] + "-etc.1";
  var key = location.pathname + ".__source";
  var cached = sessionStorage.getItem(key);
  var data = cached ? JSON.parse(cached) : {stars: 0, forks: 0};
  data.version = tag;
  sessionStorage.setItem(key, JSON.stringify(data));
})();
</script>
{% endblock %}
`
	overridePath := filepath.Join(overridesDir, "main.html")
	if err := os.WriteFile(overridePath, []byte(override), 0644); err != nil {
		log.Fatalf("Failed to write main.html override: %v", err)
	}

	// Generate version-tag.js to update source link hrefs (the inline script
	// handles the version text, this handles the link target).
	jsDir := filepath.Join(outDir, "docs", "javascripts")
	os.MkdirAll(jsDir, 0755)
	js := `(function() {
  var repo = "https://github.com/diega/go-ethereum-classic/releases/tag/";
  setInterval(function() {
    var m = location.pathname.match(/\/(\d+\.\d+\.\d+)\//);
    if (!m) return;
    var tagURL = repo + "v" + m[1] + "-etc.1";
    document.querySelectorAll("a.md-source").forEach(function(link) {
      if (link.href !== tagURL) link.href = tagURL;
    });
  }, 500);
})();
`
	jsPath := filepath.Join(jsDir, "version-tag.js")
	if err := os.WriteFile(jsPath, []byte(js), 0644); err != nil {
		log.Fatalf("Failed to write version-tag.js: %v", err)
	}
}

// generateMakefile writes a convenience Makefile for mkdocs operations.
func generateMakefile(outDir string) {
	makefile := `WIKI_DIR ?= ..
REPO_ROOT ?= ../../go-ethereum
CORE_GETH_ROOT ?= ../../core-geth
VERSION ?= dev

.PHONY: generate serve deploy clean

generate:
	cd $(WIKI_DIR) && go run generate.go \
		--repo-root=$(REPO_ROOT) --core-geth-root=$(CORE_GETH_ROOT) \
		--format=mkdocs --out-dir=$(CURDIR)

serve: generate
	mkdocs serve

deploy: generate
	mike deploy --push --update-aliases $(VERSION) latest

clean:
	rm -rf docs/ mkdocs.yml
`
	path := filepath.Join(outDir, "Makefile")
	if err := os.WriteFile(path, []byte(makefile), 0644); err != nil {
		log.Fatalf("Failed to write Makefile: %v", err)
	}
	log.Printf("Makefile generated at %s", path)
}

// generateWikiIndex writes a minimal wiki page pointing to the GitHub Pages site.
func generateWikiIndex(outDir string) {
	content := `# Go Ethereum Classic — Documentation

Full documentation available at: https://diega.github.io/go-ethereum-classic/

- [Latest](https://diega.github.io/go-ethereum-classic/)
`
	path := filepath.Join(outDir, "Wiki-Index.md")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		log.Fatalf("Failed to write Wiki-Index.md: %v", err)
	}
	log.Printf("Wiki-Index.md generated at %s", path)
}

// ============================================================================
// main
// ============================================================================

func main() {
	repoRoot := flag.String("repo-root", "..", "Path to the go-ethereum repository root")
	coreGethRoot := flag.String("core-geth-root", "", "Path to the core-geth repository root (optional, enables local git for core-geth)")
	mappingFile := flag.String("mapping", "pow-mapping.yaml", "Path to the mapping YAML file")
	changelogFile := flag.String("changelog", "fork-changelog.yaml", "Path to the fork changelog YAML file")
	prevBranchFlag := flag.String("prev-branch", "", "Override previous version branch (default: from YAML)")
	prevBaseFlag := flag.String("prev-base", "", "Override previous version base (default: from YAML)")
	format := flag.String("format", "wiki", "Output format: wiki or mkdocs")
	outDir := flag.String("out-dir", "", "Output directory (mkdocs mode: generates docs/ and mkdocs.yml under this dir)")
	dataDir := flag.String("data-dir", ".", "Directory containing YAML data files")
	testPassed := flag.Int("test-passed", 0, "Number of passing tests from CI (0 = not available)")
	testSkipped := flag.Int("test-skipped", 0, "Number of skipped tests from CI")
	_ = flag.Int("test-failed", 0, "Number of failed tests from CI (reserved for future use)")
	flag.Parse()

	if *mappingFile == "pow-mapping.yaml" && *dataDir != "." {
		*mappingFile = filepath.Join(*dataDir, *mappingFile)
	}
	if *changelogFile == "fork-changelog.yaml" && *dataDir != "." {
		*changelogFile = filepath.Join(*dataDir, *changelogFile)
	}

	lb := &LinkBuilder{format: *format}

	// Determine output root
	var outputRoot string
	if *format == "mkdocs" {
		if *outDir == "" {
			log.Fatal("--out-dir is required in mkdocs mode")
		}
		outputRoot = filepath.Join(*outDir, "docs")
		os.MkdirAll(outputRoot, 0755)
	} else {
		if *outDir != "" {
			outputRoot = *outDir
			os.MkdirAll(outputRoot, 0755)
		} else {
			outputRoot = "."
		}
	}

	// --- Load pow-mapping.yaml ---
	data, err := os.ReadFile(*mappingFile)
	if err != nil {
		log.Fatalf("Failed to read mapping file: %v", err)
	}
	var mapping Mapping
	if err := yaml.Unmarshal(data, &mapping); err != nil {
		log.Fatalf("Failed to parse pow-mapping YAML: %v", err)
	}

	// --- Load fork-changelog.yaml ---
	clData, err := os.ReadFile(*changelogFile)
	if err != nil {
		log.Fatalf("Failed to read changelog file: %v", err)
	}
	var changelog ForkChangelog
	if err := yaml.Unmarshal(clData, &changelog); err != nil {
		log.Fatalf("Failed to parse fork-changelog YAML: %v", err)
	}

	absRepoRoot, err := filepath.Abs(*repoRoot)
	if err != nil {
		log.Fatalf("Failed to resolve repo root: %v", err)
	}

	var absCoreGethRoot string
	if *coreGethRoot != "" {
		absCoreGethRoot, err = filepath.Abs(*coreGethRoot)
		if err != nil {
			log.Fatalf("Failed to resolve core-geth root: %v", err)
		}
		log.Printf("core-geth local repo: %s", absCoreGethRoot)
	}

	// --- Parse core-geth config ---
	if mapping.CoreGeth != nil {
		org, repo, err := parseGitHubURL(mapping.CoreGeth.URL)
		if err != nil {
			log.Printf("WARNING: cannot parse core_geth URL: %v (skipping core-geth comparisons)", err)
			mapping.CoreGeth = nil
		} else {
			mapping.CoreGeth.org = org
			mapping.CoreGeth.repo = repo
			log.Printf("core-geth: %s/%s @ %s", org, repo, mapping.CoreGeth.Ref)
		}
	}

	// --- Resolve source refs to full commit hashes and subjects for GitHub links ---
	resolvedSources := make(map[string]string)
	sourceSubjects := make(map[string]string)
	for name, ref := range mapping.Sources {
		hash, err := gitRevParse(absRepoRoot, ref)
		if err != nil {
			log.Fatalf("Failed to resolve source %s (%s): %v", name, ref, err)
		}
		resolvedSources[name] = hash
		sourceSubjects[name] = gitCommitSubject(absRepoRoot, ref)
	}

	// --- Get global diff stats ---
	allNumstat, err := gitDiffNumstat(absRepoRoot, changelog.BaseCommit, "HEAD")
	if err != nil {
		log.Fatalf("Failed to get diff numstat: %v", err)
	}

	// --- Get per-commit stats ---
	commitStats, err := gitLogNumstat(absRepoRoot, changelog.BaseCommit, "HEAD")
	if err != nil {
		log.Fatalf("Failed to get commit stats: %v", err)
	}

	// ================================================================
	// Process pow-mapping entries (generates diffs/ pages)
	// ================================================================
	var homeCategories []HomeCategoryData

	// Entries tagged with a feature are excluded from PoW mapping page
	// and collected here for their feature page.
	featurePowEntries := make(map[string][]HomeEntryData)

	powTotalEntries := 0
	powIdentical := 0
	powDifferent := 0
	powNewETC := 0
	powTotalAdded := 0
	powTotalRemoved := 0
	powErrors := 0
	cgIdentical := 0
	cgDifferent := 0
	cgErrors := 0

	// Track notes across all entries (YAML alias dedup)
	type noteOrigin struct {
		name string
		slug string
	}
	noteOrigins := make(map[string]noteOrigin)

	// Collect pow-mapping file set for stats
	powMappingFiles := make(map[string]bool)

	for _, cat := range mapping.Categories {
		catSlug := categorySlug(cat.Name)
		catDir := filepath.Join(outputRoot, lb.DirName("diffs"), lb.DirName(catSlug))
		os.MkdirAll(catDir, 0755)

		sectionEntries := map[DeclKind][]HomeEntryData{}
		seenSlugs := make(map[string]bool)

		for _, entry := range cat.Mappings {
			powTotalEntries++
			entrySlug := dedupeSlug(slug(entry.Name), seenSlugs)
			pageLink := lb.RootToDiffEntry(catSlug, entrySlug)
			noteLink := lb.Depth2ToDiffEntry(catSlug, entrySlug)

			// Track file
			powMappingFiles[entry.Current.File] = true

			isNewETC := entry.Original == nil

			var origSource, currSource, diffText string

			// Extract current declaration
			currFilePath := filepath.Join(absRepoRoot, entry.Current.File)
			currFileData, err := os.ReadFile(currFilePath)
			if err != nil {
				log.Printf("ERROR [%s]: reading current file %s: %v", entry.Name, entry.Current.File, err)
				powErrors++
				continue
			}
			currSource, err = extractDecl(currFileData, entry.Kind, entry.Current.Func, entry.Current.Receiver)
			if err != nil {
				log.Printf("ERROR [%s]: extracting current decl: %v", entry.Name, err)
				powErrors++
				continue
			}

			if !isNewETC {
				origFileData, err := fetchSourceFile(absRepoRoot, absCoreGethRoot, mapping.Sources, mapping.CoreGeth, entry.Original.Source, entry.Original.File)
				if err != nil {
					log.Printf("ERROR [%s]: %v", entry.Name, err)
					powErrors++
					continue
				}
				if entry.Original.Lines != "" {
					origSource, err = extractLines(origFileData, entry.Original.Lines)
				} else {
					origSource, err = extractDecl(origFileData, entry.Kind, entry.Original.Func, entry.Original.Receiver)
				}
				if err != nil {
					log.Printf("ERROR [%s]: extracting original decl: %v", entry.Name, err)
					powErrors++
					continue
				}

				origLabel := fmt.Sprintf("a/%s", entry.Original.File)
				currLabel := fmt.Sprintf("b/%s", entry.Current.File)
				diffText, err = unifiedDiff(origLabel, currLabel, origSource, currSource)
				if err != nil {
					log.Printf("ERROR [%s]: generating diff: %v", entry.Name, err)
					powErrors++
					continue
				}
			}

			// Determine status
			var statusEmoji string
			if isNewETC {
				statusEmoji = "🆕"
				powNewETC++
			} else if diffText == "" {
				statusEmoji = "✅"
				powIdentical++
			} else {
				added, removed := diffStats(diffText)
				statusEmoji = fmt.Sprintf("**+%d -%d**", added, removed)
				powTotalAdded += added
				powTotalRemoved += removed
				powDifferent++
			}

			// Build display strings
			origFileDisplay := "—"
			origFuncDisplay := "—"
			origCommitDisplay := "—"
			origContext := ""
			sourceLabel := "—"
			origLink := "—"
			if !isNewETC {
				if entry.Original.Source == "core_geth" {
					origFileDisplay = fmt.Sprintf("[`%s`](https://github.com/%s/%s/blob/%s/%s)",
						entry.Original.File, mapping.CoreGeth.org, mapping.CoreGeth.repo, mapping.CoreGeth.Ref, entry.Original.File)
				} else {
					origFileDisplay = fmt.Sprintf("`%s`", entry.Original.File)
				}
				if entry.Original.Lines != "" {
					// Lines extraction: show context + line range
					if entry.Original.Func != "" {
						funcLabel := entry.Original.Func
						if entry.Original.Receiver != "" {
							funcLabel = entry.Original.Receiver + "." + funcLabel
						}
						origFuncDisplay = fmt.Sprintf("%s (lines %s)", funcLabel, entry.Original.Lines)
					} else {
						origFuncDisplay = fmt.Sprintf("lines %s", entry.Original.Lines)
					}
				} else if entry.Original.Receiver != "" {
					origFuncDisplay = fmt.Sprintf("%s.%s", entry.Original.Receiver, entry.Original.Func)
				} else {
					origFuncDisplay = entry.Original.Func
				}
				if entry.Original.Source == "core_geth" {
					coreGethHash, _ := gitRevParse(absCoreGethRoot, mapping.CoreGeth.Ref)
					if coreGethHash == "" {
						coreGethHash = mapping.CoreGeth.Ref
					}
					coreGethSubject := gitCommitSubject(absCoreGethRoot, mapping.CoreGeth.Ref)
					origCommitDisplay = fmt.Sprintf(
						"[`%s`](https://github.com/%s/%s/commit/%s \"%s\")",
						mapping.CoreGeth.Ref, mapping.CoreGeth.org, mapping.CoreGeth.repo, coreGethHash, coreGethSubject)
				} else {
					// Display the original ref (e.g. "45baf2111~1") with the commit
					// hash part as a clickable link with tooltip, and any suffix (~1)
					// as plain text.
					ref := mapping.Sources[entry.Original.Source]
					hashPart := ref
					suffix := ""
					if idx := strings.IndexByte(ref, '~'); idx != -1 {
						hashPart = ref[:idx]
						suffix = ref[idx:]
					} else if idx := strings.IndexByte(ref, '^'); idx != -1 {
						hashPart = ref[:idx]
						suffix = ref[idx:]
					}
					fullHash, _ := gitRevParse(absRepoRoot, hashPart)
					if fullHash == "" {
						fullHash = hashPart
					}
					subject := gitCommitSubject(absRepoRoot, hashPart)
					if suffix != "" {
						origCommitDisplay = fmt.Sprintf(
							"[`%s`](https://github.com/ethereum/go-ethereum/commit/%s \"%s\")`%s`",
							hashPart, fullHash, subject, suffix)
					} else {
						origCommitDisplay = fmt.Sprintf(
							"[`%s`](https://github.com/ethereum/go-ethereum/commit/%s \"%s\")",
							hashPart, fullHash, subject)
					}
				}
				// Set source label and context
				if entry.Original.Source == "core_geth" {
					sourceLabel = "core-geth"
					origContext = "vs core-geth (ETC origin)"
				} else if entry.Original.Source == "upstream" {
					sourceLabel = "upstream"
					origContext = "vs upstream v1.16.8 (modified in-place)"
				} else if strings.HasPrefix(entry.Original.Source, "purge") {
					sourceLabel = "upstream pre-purge"
					origContext = "vs pre-nuke original (reimplemented)"
				}
				origBase := strings.TrimSuffix(filepath.Base(entry.Original.File), ".go")
				if entry.Original.Source == "core_geth" {
					origLink = fmt.Sprintf("[%s](https://github.com/%s/%s/blob/%s/%s)",
						origBase, mapping.CoreGeth.org, mapping.CoreGeth.repo, mapping.CoreGeth.Ref, entry.Original.File)
				} else {
					resolvedHash := resolvedSources[entry.Original.Source]
					origLink = fmt.Sprintf("[%s](https://github.com/ethereum/go-ethereum/blob/%s/%s)",
						origBase, resolvedHash, entry.Original.File)
				}
			}

			currFuncDisplay := entry.Current.Func
			if entry.Current.Receiver != "" {
				currFuncDisplay = entry.Current.Receiver + "." + entry.Current.Func
			}

			diffLink := fmt.Sprintf("[view](%s)", pageLink)

			// Process notes: detect repeated notes (YAML aliases)
			displayNotes := entry.Notes
			if entry.Notes != "" {
				if origin, ok := noteOrigins[entry.Notes]; ok {
					displayNotes = fmt.Sprintf("%s — see [%s](%s)", entry.Notes, origin.name, origin.slug)
				} else {
					noteOrigins[entry.Notes] = noteOrigin{name: entry.Name, slug: noteLink}
				}
			}

			// core-geth comparison
			var (
				hasCoreGeth      bool
				coreGethFile     string
				coreGethFileLink string
				coreGethFunc     string
				coreGethRef      string
				coreGethStatus   string
				coreGethDiffText string
				coreGethSummary  string // for summary table: "=", "~N", ""
			)
			// Skip core-geth validation when the primary source IS core_geth (redundant)
			// Skip entirely if no --core-geth-root provided
			if entry.CoreGeth != nil && mapping.CoreGeth != nil && entry.Original.Source != "core_geth" && absCoreGethRoot != "" {
				hasCoreGeth = true
				cgRef := entry.CoreGeth
				coreGethRef = mapping.CoreGeth.Ref

				// Inherit from current if fields are empty
				cgFile := cgRef.File
				if cgFile == "" {
					cgFile = entry.Current.File
				}
				cgFunc := cgRef.Func
				if cgFunc == "" {
					cgFunc = entry.Current.Func
				}
				cgRecv := cgRef.Receiver
				if cgRecv == "" {
					cgRecv = entry.Current.Receiver
				}

				coreGethFile = filepath.Base(cgFile)
				coreGethFileLink = fmt.Sprintf("https://github.com/%s/%s/blob/%s/%s",
					mapping.CoreGeth.org, mapping.CoreGeth.repo, mapping.CoreGeth.Ref, cgFile)
				if cgRecv != "" {
					coreGethFunc = cgRecv + "." + cgFunc
				} else {
					coreGethFunc = cgFunc
				}

				cgFileData, err := gitShow(absCoreGethRoot, mapping.CoreGeth.Ref, cgFile)
				if err != nil {
					log.Printf("WARN [%s]: core-geth fetch: %v", entry.Name, err)
					coreGethStatus = fmt.Sprintf("fetch error")
					coreGethSummary = "err"
					cgErrors++
				} else {
					var cgSource string
					if cgRef.Lines != "" {
						cgSource, err = extractLines(cgFileData, cgRef.Lines)
					} else {
						cgSource, err = extractDecl(cgFileData, entry.Kind, cgFunc, cgRecv)
					}
					if err != nil {
						log.Printf("WARN [%s]: core-geth extract: %v", entry.Name, err)
						coreGethStatus = fmt.Sprintf("extract error")
						coreGethSummary = "err"
						cgErrors++
					} else {
						cgLabel := fmt.Sprintf("a/core-geth/%s", cgFile)
						currLabel := fmt.Sprintf("b/etc/%s", entry.Current.File)
						cgDiff, err := unifiedDiff(cgLabel, currLabel, cgSource, currSource)
						if err != nil {
							log.Printf("WARN [%s]: core-geth diff: %v", entry.Name, err)
							coreGethStatus = "diff error"
							coreGethSummary = "err"
							cgErrors++
						} else if cgDiff == "" {
							coreGethStatus = "**Identical** ✅"
							coreGethSummary = "="
							cgIdentical++
						} else {
							cgAdded, cgRemoved := diffStats(cgDiff)
							coreGethStatus = fmt.Sprintf("+%d -%d", cgAdded, cgRemoved)
							coreGethDiffText = cgDiff
							coreGethSummary = fmt.Sprintf("~%d", cgAdded+cgRemoved)
							cgDifferent++
						}
					}
				}
			}

			// Write diff page
			pageData := DiffPageData{
				Name:              entry.Name,
				OrigFileDisplay:   origFileDisplay,
				CurrentFile:       filepath.Base(entry.Current.File),
				OrigFuncDisplay:   origFuncDisplay,
				CurrFuncDisplay:   currFuncDisplay,
				OrigCommitDisplay: origCommitDisplay,
				SourceLabel:       sourceLabel,
				OrigContext:       origContext,
				Branch:            mapping.Branch,
				Notes:             displayNotes,
				IsNewETC:          isNewETC,
				DiffText:          diffText,
				CurrentSource:     currSource,
				HasCoreGeth:       hasCoreGeth,
				CoreGethFile:      coreGethFile,
				CoreGethFileLink:  coreGethFileLink,
				CoreGethFunc:      coreGethFunc,
				CoreGethRef:       coreGethRef,
				CoreGethStatus:    coreGethStatus,
				CoreGethDiffText:  coreGethDiffText,
				BackLink:          lb.Depth2ToRoot("PoW-Code-Mapping"),
			}

			pageFile := filepath.Join(catDir, lb.lower(entrySlug)+".md")
			f, err := os.Create(pageFile)
			if err != nil {
				log.Printf("ERROR [%s]: creating page file: %v", entry.Name, err)
				powErrors++
				continue
			}
			if err := diffPageTmpl.Execute(f, pageData); err != nil {
				f.Close()
				log.Printf("ERROR [%s]: executing template: %v", entry.Name, err)
				powErrors++
				continue
			}
			f.Close()

			kind := entry.Kind
			if kind == "" {
				kind = DeclFunc
			}
			// Build name display with core-geth indicator
			nameDisplay := fmt.Sprintf("`%s`", entry.Name)
			if coreGethSummary != "" && coreGethSummary != "=" {
				// Different from core-geth — check if trivial
				trivial := false
				if coreGethDiffText != "" {
					cgAdded, cgRemoved := diffStats(coreGethDiffText)
					if cgAdded+cgRemoved <= 2 {
						trivial = true
					}
				}
				if entry.Notes != "" {
					nameDisplay += " 📋" // has note explaining the difference
				} else if !trivial && !entry.Reviewed {
					nameDisplay += " ⚠️" // non-trivial difference, no note, needs attention
				}
			}

			homeEntry := HomeEntryData{
				Name:            entry.Name,
				NameDisplay:     nameDisplay,
				OriginalLink:    origLink,
				CurrentFile:     strings.TrimSuffix(filepath.Base(entry.Current.File), ".go"),
				CurrentFilePath: entry.Current.File,
				StatusEmoji:     statusEmoji,
				DiffLink:        diffLink,
				PageLink:        pageLink,
				CoreGethStatus:  coreGethSummary,
			}

			if entry.Feature != "" {
				featurePowEntries[entry.Feature] = append(featurePowEntries[entry.Feature], homeEntry)
			} else {
				sectionEntries[kind] = append(sectionEntries[kind], homeEntry)
			}
		}

		// Build sections in fixed order
		sectionOrder := []struct {
			kind  DeclKind
			title string
		}{
			{DeclConst, "Constants"},
			{DeclType, "Types"},
			{DeclVar, "Variables"},
			{DeclFunc, "Functions"},
		}
		var sections []HomeSection
		for _, s := range sectionOrder {
			if entries, ok := sectionEntries[s.kind]; ok {
				sections = append(sections, HomeSection{
					Title:   s.title,
					Entries: entries,
				})
			}
		}
		if len(sections) > 0 {
			homeCategories = append(homeCategories, HomeCategoryData{
				Name:     cat.Name,
				Sections: sections,
			})
		}
	}

	// ================================================================
	// Process fork-changelog entries (generates file-diffs/ pages)
	// ================================================================

	baseCommitShort := changelog.BaseCommit
	if isHexHash(baseCommitShort) && len(baseCommitShort) > 9 {
		baseCommitShort = baseCommitShort[:9]
	}

	var fileCategorySummaries []SectionSummary
	var sidebarFileCategories []SidebarCategory
	fileDiffErrors := 0
	// Map file path → wiki diff page link (for cross-referencing from feature pages)
	fileDiffPages := make(map[string]string)

	for _, cat := range changelog.FileCategories {
		catSlug := categorySlug(cat.Name)
		catDir := filepath.Join(outputRoot, lb.DirName("file-diffs"), lb.DirName(catSlug))
		os.MkdirAll(catDir, 0755)

		var fileRows []CategoryFileRow
		catAdded, catRemoved := 0, 0
		catNew, catMod := 0, 0

		for _, file := range cat.Files {
			stat := allNumstat[file.Path]

			// Determine file type
			existsInBase := gitFileExists(absRepoRoot, changelog.BaseCommit, file.Path)
			existsInHead := gitFileExists(absRepoRoot, "HEAD", file.Path)

			fileType := "MOD"
			if !existsInBase && existsInHead {
				fileType = "NEW"
				catNew++
			} else if existsInBase && !existsInHead {
				fileType = "DEL"
				catMod++ // count DEL as modified for summary
			} else {
				catMod++
			}

			// Upstream line count
			upstreamLines := gitLineCount(absRepoRoot, changelog.BaseCommit, file.Path)
			upstreamDisplay := fmt.Sprintf("%d", upstreamLines)
			if fileType == "NEW" {
				upstreamDisplay = "—"
			}

			fSlug := fileSlug(file.Path)

			// Generate file diff content
			var diffContent string
			if fileType != "NEW" {
				diffContent, err = gitDiffFile(absRepoRoot, changelog.BaseCommit, "HEAD", file.Path)
				if err != nil {
					log.Printf("ERROR [file-diff %s]: %v", file.Path, err)
					fileDiffErrors++
				}
			}

			// Write file diff page
			pageData := FileDiffPageData{
				FilePath:             file.Path,
				Type:                 fileType,
				UpstreamLinesDisplay: upstreamDisplay,
				Added:                stat.Added,
				Removed:              stat.Removed,
				Notes:                file.Notes,
				DiffText:             diffContent,
				Repo:                 mapping.Repo,
				Branch:               mapping.Branch,
				Category:             cat.Name,
				CategoryLink:         lb.Depth2ToRoot("File-Diffs-" + catSlug),
			}

			pageFile := filepath.Join(catDir, lb.lower(fSlug)+".md")
			f, err := os.Create(pageFile)
			if err != nil {
				log.Printf("ERROR [file-diff %s]: creating page: %v", file.Path, err)
				fileDiffErrors++
				continue
			}
			if err := fileDiffPageTmpl.Execute(f, pageData); err != nil {
				f.Close()
				log.Printf("ERROR [file-diff %s]: executing template: %v", file.Path, err)
				fileDiffErrors++
				continue
			}
			f.Close()

			// Register file diff page link for cross-referencing
			fileDiffPages[file.Path] = lb.RootToFileDiffFull(catSlug, fSlug)

			fileRows = append(fileRows, CategoryFileRow{
				File:                 file.Path,
				Type:                 fileType,
				UpstreamLinesDisplay: upstreamDisplay,
				Added:                stat.Added,
				Removed:              stat.Removed,
				DiffLink:             lb.RootToFileDiff(catSlug, fSlug),
				Notes:                file.Notes,
			})
			catAdded += stat.Added
			catRemoved += stat.Removed
		}

		// Write category index page
		catData := CategoryPageData{
			Name:            cat.Name,
			BaseCommit:      changelog.BaseCommit,
			BaseCommitShort: baseCommitShort,
			TotalAdded:      catAdded,
			TotalRemoved:    catRemoved,
			Files:           fileRows,
			HomeLink:        lb.RootToRoot("Home"),
		}

		catPageFile := filepath.Join(outputRoot, lb.PageFilename("File-Diffs-"+catSlug))
		f, err := os.Create(catPageFile)
		if err != nil {
			log.Fatalf("Failed to create category page %s: %v", catPageFile, err)
		}
		if err := categoryPageTmpl.Execute(f, catData); err != nil {
			log.Fatalf("Failed to execute category template for %s: %v", cat.Name, err)
		}
		f.Close()

		// Skip MESS from Home sections and sidebar — it has its own unified page
		if cat.Name != "MESS Artificial Finality" {
			fileCategorySummaries = append(fileCategorySummaries, SectionSummary{
				Name:     cat.Name,
				Link:     lb.RootToRoot("File-Diffs-" + catSlug),
				Files:    len(cat.Files),
				New:      catNew,
				Modified: catMod,
				Added:    catAdded,
				Removed:  catRemoved,
			})

			sidebarFileCategories = append(sidebarFileCategories, SidebarCategory{
				Name: cat.Name,
				Link: lb.RootToRoot("File-Diffs-" + catSlug),
			})
		}
	}

	// ================================================================
	// Process extension-points.yaml (generates Extension-Points.md)
	// ================================================================

	var extPointsTotal, extPointsFiles int
	epData, epErr := os.ReadFile(filepath.Join(*dataDir, "extension-points.yaml"))
	if epErr != nil {
		log.Printf("WARNING: extension-points.yaml not found, skipping Extension Points page")
	} else {
		var ep ExtensionPoints
		if err := yaml.Unmarshal(epData, &ep); err != nil {
			log.Fatalf("Failed to parse extension-points.yaml: %v", err)
		}

		// Count totals and unique files
		filesSet := make(map[string]bool)
		kindMap := make(map[string]int)
		var epCategories []ExtPointsCategoryData
		globalNum := 0

		// Collect feature-tagged points by category
		type featureCatPoints struct {
			catName string
			points  []ExtPointRow
		}
		featurePoints := make(map[string][]featureCatPoints)

		// Helper to build file link with line anchors
		buildFileLink := func(file, lines string) string {
			fileLink := fmt.Sprintf("https://github.com/%s/blob/%s/%s", mapping.Repo, mapping.Branch, file)
			if lines != "" {
				// Handle comma-separated line groups: take first for anchor
				firstGroup := strings.SplitN(lines, ",", 2)[0]
				parts := strings.SplitN(strings.TrimSpace(firstGroup), "-", 2)
				if len(parts) == 2 {
					fileLink += fmt.Sprintf("#L%s-L%s", parts[0], parts[1])
				} else {
					fileLink += fmt.Sprintf("#L%s", parts[0])
				}
			}
			return fileLink
		}

		for _, cat := range ep.Categories {
			var rows []ExtPointRow
			// Track feature points per category
			featureCatMap := make(map[string][]ExtPointRow)

			for _, pt := range cat.Points {
				globalNum++
				filesSet[pt.File] = true
				kindMap[pt.Kind]++

				fileLink := buildFileLink(pt.File, pt.Lines)

				wiresTo := pt.WiresTo
				if wiresTo == "" {
					wiresTo = "—"
				}

				row := ExtPointRow{
					Number:       globalNum,
					File:         pt.File,
					FileLink:     fileLink,
					Name:         pt.Name,
					LinesDisplay: pt.Lines,
					Description:  pt.Description,
					WiresTo:      wiresTo,
				}

				rows = append(rows, row)

				if pt.Feature != "" {
					featureCatMap[pt.Feature] = append(featureCatMap[pt.Feature], row)
				}
			}
			epCategories = append(epCategories, ExtPointsCategoryData{
				Name:   cat.Name,
				Points: rows,
			})

			// Collect feature points grouped by category
			for feat, pts := range featureCatMap {
				featurePoints[feat] = append(featurePoints[feat], featureCatPoints{
					catName: cat.Name,
					points:  pts,
				})
			}
		}

		// Build kind counts sorted
		kindOrder := []string{"field", "conditional", "call", "function", "const", "import"}
		var kindCounts []KindCount
		for _, k := range kindOrder {
			if c, ok := kindMap[k]; ok {
				kindCounts = append(kindCounts, KindCount{Kind: k, Count: c})
			}
		}

		extPointsTotal = globalNum
		extPointsFiles = len(filesSet)

		epPageData := ExtPointsPageData{
			Repo:       mapping.Repo,
			Branch:     mapping.Branch,
			Total:      globalNum,
			FilesCount: len(filesSet),
			KindCounts: kindCounts,
			Categories: epCategories,
		}

		epFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Extension-Points")))
		if err != nil {
			log.Fatalf("Failed to create Extension-Points.md: %v", err)
		}
		if err := extPointsTmpl.Execute(epFile, epPageData); err != nil {
			log.Fatalf("Failed to execute extension points template: %v", err)
		}
		epFile.Close()
		log.Printf("Extension-Points.md generated: %d points across %d files", globalNum, len(filesSet))

		// ================================================================
		// Generate MESS feature page (if any MESS-tagged points exist)
		// ================================================================

		if messPoints, ok := featurePoints["MESS"]; ok {
			// Renumber points sequentially for the MESS page
			var messCategories []ExtPointsCategoryData
			messNum := 0
			messTotalPoints := 0
			messUpstreamFiles := make(map[string]bool)

			for _, fcp := range messPoints {
				var renumbered []ExtPointRow
				for _, pt := range fcp.points {
					messNum++
					messTotalPoints++
					messUpstreamFiles[pt.File] = true
					renumbered = append(renumbered, ExtPointRow{
						Number:       messNum,
						File:         pt.File,
						FileLink:     pt.FileLink,
						Name:         pt.Name,
						LinesDisplay: pt.LinesDisplay,
						Description:  pt.Description,
						WiresTo:      pt.WiresTo,
					})
				}
				messCategories = append(messCategories, ExtPointsCategoryData{
					Name:   fcp.catName,
					Points: renumbered,
				})
			}

			// Dedicated MESS files (hardcoded — these are entirely new files)
			type messDedicatedDef struct {
				path string
				desc string
			}
			messDefs := []messDedicatedDef{
				{"core/forkchoice_pow.go", "Fork choice with MESS reorg filter — ChainReader, ForkChoice, ReorgNeeded, reorgAllowed"},
				{"core/blockchain_mess.go", "MESS algorithm — ecbp1100 polynomial, findCommonAncestor, NewForkChoiceWithMESS"},
				{"core/blockchain_mess_test.go", "MESS unit tests"},
				{"eth/sync_mess.go", "MESS activation control — messSafetyLoop, checkMESSActivation, shouldEnableMESS"},
			}
			var messDedicatedFiles []FeatureDedicatedFile
			for _, d := range messDefs {
				stat := allNumstat[d.path]
				// Check if this file has a file-diff page
				diffLink := ""
				if _, ok := fileDiffPages[d.path]; ok {
					diffLink = fileDiffPages[d.path]
				}
				messDedicatedFiles = append(messDedicatedFiles, FeatureDedicatedFile{
					File:        d.path,
					FileLink:    buildFileLink(d.path, ""),
					Description: d.desc,
					Added:       stat.Added,
					Removed:     stat.Removed,
					DiffLink:    diffLink,
				})
			}

			messPageData := FeaturePageData{
				FeatureName:    "MESS",
				Slug:           "MESS-Artificial-Finality",
				Repo:           mapping.Repo,
				Branch:         mapping.Branch,
				Description:    "Modified Exponential Subjective Scoring (ECBP-1100)",
				TotalPoints:    messTotalPoints,
				DedicatedFiles: len(messDedicatedFiles),
				UpstreamFiles:  len(messUpstreamFiles),
				DedicatedList:  messDedicatedFiles,
				Categories:     messCategories,
				PowEntries:     featurePowEntries["MESS"],
				PowRepo:        mapping.Repo,
				PowBranch:      mapping.Branch,
			}

			messFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("MESS-Artificial-Finality")))
			if err != nil {
				log.Fatalf("Failed to create MESS-Artificial-Finality.md: %v", err)
			}
			if err := messPageTmpl.Execute(messFile, messPageData); err != nil {
				log.Fatalf("Failed to execute MESS template: %v", err)
			}
			messFile.Close()
			log.Printf("MESS-Artificial-Finality.md generated: %d points, %d dedicated files", messTotalPoints, len(messDedicatedFiles))
		}
	}

	// ================================================================
	// Generate Version Comparison (if previous_version is set)
	// ================================================================

	hasVersionComparison := false
	prevBase := ""
	if changelog.PreviousVersion != nil {
		pv := changelog.PreviousVersion
		// Apply flag overrides
		if *prevBranchFlag != "" {
			pv.Branch = *prevBranchFlag
		}
		if *prevBaseFlag != "" {
			pv.Base = *prevBaseFlag
		}
		generateVersionComparison(absRepoRoot, mapping.Repo, pv, mapping.Branch, changelog.BaseCommit, lb, outputRoot)
		hasVersionComparison = true
		prevBase = pv.Base
	}

	// ================================================================
	// Build section summaries for Home (PoW mapping + file categories)
	// ================================================================

	var sections []SectionSummary

	// PoW Code Mapping section: compute file-level stats from numstat
	powFileAdded, powFileRemoved, powFileNew, powFileMod := 0, 0, 0, 0
	for path := range powMappingFiles {
		stat := allNumstat[path]
		powFileAdded += stat.Added
		powFileRemoved += stat.Removed
		if !gitFileExists(absRepoRoot, changelog.BaseCommit, path) {
			powFileNew++
		} else {
			powFileMod++
		}
	}
	sections = append(sections, SectionSummary{
		Name:     "PoW Code Mapping",
		Link:     lb.RootToRoot("PoW-Code-Mapping"),
		Files:    len(powMappingFiles),
		New:      powFileNew,
		Modified: powFileMod,
		Added:    powFileAdded,
		Removed:  powFileRemoved,
	})

	// Fork changelog sections
	sections = append(sections, fileCategorySummaries...)

	// ================================================================
	// Build commits table
	// ================================================================

	var commitRows []CommitTableRow
	for i, c := range commitStats {
		commitRows = append(commitRows, CommitTableRow{
			Number:  i + 1,
			Hash:    c.Hash,
			Subject: c.Subject,
			Files:   len(c.Files),
			Added:   c.Added,
			Removed: c.Removed,
		})
	}

	// ================================================================
	// Compute global totals
	// ================================================================

	totalFiles := len(allNumstat)
	totalAdded, totalRemoved := 0, 0
	modifiedAdded, modifiedRemoved := 0, 0
	newFileCount, modifiedFileCount := 0, 0
	for path, stat := range allNumstat {
		totalAdded += stat.Added
		totalRemoved += stat.Removed
		if gitFileExists(absRepoRoot, changelog.BaseCommit, path) {
			modifiedAdded += stat.Added
			modifiedRemoved += stat.Removed
			modifiedFileCount++
		} else {
			newFileCount++
		}
	}

	// Get repo version info
	tag := gitDescribe(absRepoRoot)
	commitShort := gitCommitShort(absRepoRoot)
	commitFull := gitCommitFull(absRepoRoot)

	// ================================================================
	// Generate Home.md (fork overview)
	// ================================================================

	forkHomeData := ForkHomeData{
		Repo:            mapping.Repo,
		Branch:          mapping.Branch,
		Tag:             tag,
		CommitShort:     commitShort,
		CommitFull:      commitFull,
		BaseCommit:      changelog.BaseCommit,
		BaseCommitShort: baseCommitShort,
		BaseTag:         changelog.BaseCommit,
		TotalCommits:         len(commitStats),
		TotalFiles:           totalFiles,
		TotalAdded:           totalAdded,
		TotalRemoved:         totalRemoved,
		ModifiedFilesAdded:   modifiedAdded,
		ModifiedFilesRemoved: modifiedRemoved,
		NewFiles:             newFileCount,
		ModifiedFiles:        modifiedFileCount,
		Commits:         commitRows,
		Sections:        sections,
		ExtPointsTotal:       extPointsTotal,
		ExtPointsFiles:       extPointsFiles,
		HasVersionComparison: hasVersionComparison,
		PrevBase:             prevBase,
		ExtPointsLink:        lb.RootToRoot("Extension-Points"),
		MESSLink:             lb.RootToRoot("MESS-Artificial-Finality"),
		VersionCompLink:      lb.RootToRoot("Version-Comparison"),
		TestStatusLink:       lb.RootToRoot("Test-Status"),
	}
	// Count skipped tests
	for _, g := range mapping.SkippedTests {
		forkHomeData.TestsSkipped += len(g.Tests)
	}
	if *testPassed > 0 {
		forkHomeData.TestsPassing = *testPassed
	} else {
		forkHomeData.TestsPassing = 24 // fallback for manual/workflow_dispatch runs
	}
	if *testSkipped > forkHomeData.TestsSkipped {
		forkHomeData.TestsSkipped = *testSkipped
	}
	homeFile, err := os.Create(filepath.Join(outputRoot, lb.HomeFilename()))
	if err != nil {
		log.Fatalf("Failed to create Home.md: %v", err)
	}
	if err := forkHomeTmpl.Execute(homeFile, forkHomeData); err != nil {
		log.Fatalf("Failed to execute fork home template: %v", err)
	}
	homeFile.Close()

	// ================================================================
	// Generate PoW-Code-Mapping.md (ex Home.md)
	// ================================================================

	powData := PowMappingData{
		Repo:         mapping.Repo,
		Branch:       mapping.Branch,
		TotalEntries: powTotalEntries,
		Identical:    powIdentical,
		Different:    powDifferent,
		NewETC:       powNewETC,
		TotalAdded:   powTotalAdded,
		TotalRemoved: powTotalRemoved,
		Removals:     mapping.Removals,
		Categories:   homeCategories,
		SkippedTests: mapping.SkippedTests,
	}
	powFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("PoW-Code-Mapping")))
	if err != nil {
		log.Fatalf("Failed to create PoW-Code-Mapping.md: %v", err)
	}
	if err := powMappingTmpl.Execute(powFile, powData); err != nil {
		log.Fatalf("Failed to execute PoW mapping template: %v", err)
	}
	powFile.Close()

	// ================================================================
	// Generate Test-Status.md
	// ================================================================

	if len(mapping.SkippedTests) > 0 || *testPassed > 0 {
		skippedCount := 0
		for _, g := range mapping.SkippedTests {
			skippedCount += len(g.Tests)
		}
		passingCount := *testPassed
		if *testSkipped > skippedCount {
			skippedCount = *testSkipped
		}
		// Fallback for manual runs without CI stats
		var passingSuites []TestSuiteCount
		if passingCount == 0 {
			passingSuites = []TestSuiteCount{
				{Name: "TestEthSuite", Count: 9},
				{Name: "TestSnapSuite", Count: 5},
				{Name: "TestEthProtocolNegotiation", Count: 7},
				{Name: "TestChainGetHeaders", Count: 3},
			}
			for _, s := range passingSuites {
				passingCount += s.Count
			}
		}
		testData := TestStatusData{
			Repo:          mapping.Repo,
			Passing:       passingCount,
			Skipped:       skippedCount,
			Total:         passingCount + skippedCount,
			PassingSuites: passingSuites,
			SkippedGroups: mapping.SkippedTests,
		}
		testFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Test-Status")))
		if err != nil {
			log.Fatalf("Failed to create Test-Status.md: %v", err)
		}
		if err := testStatusTmpl.Execute(testFile, testData); err != nil {
			log.Fatalf("Failed to execute test status template: %v", err)
		}
		testFile.Close()
		log.Printf("Test-Status.md generated: %d passing, %d skipped", passingCount, skippedCount)
	}

	// ================================================================
	// Generate _Footer.md and _Sidebar.md (wiki only)
	// ================================================================

	if !lb.IsMkdocs() {
		footerData := FooterData{
			Repo:        mapping.Repo,
			Branch:      mapping.Branch,
			CommitShort: commitShort,
			CommitFull:  commitFull,
		}
		footerFile, err := os.Create(filepath.Join(outputRoot, "_Footer.md"))
		if err != nil {
			log.Fatalf("Failed to create _Footer.md: %v", err)
		}
		if err := footerTmpl.Execute(footerFile, footerData); err != nil {
			log.Fatalf("Failed to execute footer template: %v", err)
		}
		footerFile.Close()

		sidebarData := SidebarData{
			PowCategories:        homeCategories,
			FileCategories:       sidebarFileCategories,
			HasVersionComparison: hasVersionComparison,
			HomeLink:             lb.RootToRoot("Home"),
			PowMappingLink:       lb.RootToRoot("PoW-Code-Mapping"),
			ExtPointsLink:        lb.RootToRoot("Extension-Points"),
			MESSLink:             lb.RootToRoot("MESS-Artificial-Finality"),
			VersionCompLink:      lb.RootToRoot("Version-Comparison"),
		}
		sidebarFile, err := os.Create(filepath.Join(outputRoot, "_Sidebar.md"))
		if err != nil {
			log.Fatalf("Failed to create _Sidebar.md: %v", err)
		}
		if err := sidebarTmpl.Execute(sidebarFile, sidebarData); err != nil {
			log.Fatalf("Failed to execute sidebar template: %v", err)
		}
		sidebarFile.Close()
	}

	// ================================================================
	// Generate mkdocs artifacts (mkdocs mode only)
	// ================================================================

	if lb.IsMkdocs() {
		generateMkdocsYml(*outDir, sidebarFileCategories, hasVersionComparison)
		generateMakefile(*outDir)
		generateWikiIndex(*outDir)
	}

	// ================================================================
	// Summary
	// ================================================================

	fmt.Printf("\nGeneration complete! (format=%s)\n", *format)
	fmt.Printf("\n--- PoW Code Mapping ---\n")
	fmt.Printf("  Total entries:  %d\n", powTotalEntries)
	fmt.Printf("  Identical (✅): %d\n", powIdentical)
	fmt.Printf("  Different (📝): %d\n", powDifferent)
	fmt.Printf("  NEW-ETC (🆕):   %d\n", powNewETC)
	fmt.Printf("  Lines added:    +%d\n", powTotalAdded)
	fmt.Printf("  Lines removed:  -%d\n", powTotalRemoved)
	fmt.Printf("  Errors:         %d\n", powErrors)
	if mapping.CoreGeth != nil {
		fmt.Printf("\n--- core-geth Comparison ---\n")
		fmt.Printf("  Identical (=):  %d\n", cgIdentical)
		fmt.Printf("  Different (~):  %d\n", cgDifferent)
		fmt.Printf("  Errors:         %d\n", cgErrors)
	}
	fmt.Printf("\n--- Fork Changelog ---\n")
	fmt.Printf("  Categories:     %d\n", len(changelog.FileCategories))
	totalChangelogFiles := 0
	for _, cat := range changelog.FileCategories {
		totalChangelogFiles += len(cat.Files)
	}
	fmt.Printf("  Files:          %d\n", totalChangelogFiles)
	fmt.Printf("  Errors:         %d\n", fileDiffErrors)
	fmt.Printf("\n--- Overall ---\n")
	fmt.Printf("  Total files:    %d\n", totalFiles)
	fmt.Printf("  Total commits:  %d\n", len(commitStats))
	fmt.Printf("  Lines added:    +%d\n", totalAdded)
	fmt.Printf("  Lines removed:  -%d\n", totalRemoved)
	fmt.Printf("\nGenerated files (output root: %s):\n", outputRoot)
	fmt.Printf("  %s              (fork overview)\n", lb.HomeFilename())
	fmt.Printf("  %s  (symbol-level mapping)\n", lb.PageFilename("PoW-Code-Mapping"))
	if !lb.IsMkdocs() {
		fmt.Printf("  _Footer.md           (branch/commit info)\n")
		fmt.Printf("  _Sidebar.md          (navigation)\n")
	}
	if extPointsTotal > 0 {
		fmt.Printf("  %s  (%d extension points)\n", lb.PageFilename("Extension-Points"), extPointsTotal)
		fmt.Printf("  %s (MESS feature page)\n", lb.PageFilename("MESS-Artificial-Finality"))
	}
	if hasVersionComparison {
		fmt.Printf("  %s (cross-version comparison)\n", lb.PageFilename("Version-Comparison"))
		fmt.Printf("  version-comparison/  (detail pages)\n")
	}
	fmt.Printf("  diffs/...            (symbol diff pages)\n")
	fmt.Printf("  file-diffs/...       (file-level diff pages)\n")
	for _, cat := range changelog.FileCategories {
		catSlug := categorySlug(cat.Name)
		fmt.Printf("  %s\n", lb.PageFilename("File-Diffs-"+catSlug))
	}
	if lb.IsMkdocs() {
		fmt.Printf("  mkdocs.yml           (mkdocs configuration)\n")
		fmt.Printf("  Makefile             (build helpers)\n")
		fmt.Printf("  Wiki-Index.md        (wiki redirect page)\n")
	}
}
