// generate.go — Generates wiki pages from pow-mapping.yaml and fork-changelog.yaml
//
// Usage:
//
//	go run generate.go --repo-root=/path/to/go-ethereum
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
	repo         string
	branch       string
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
	DeclFunc  DeclKind = "func" // default
	DeclVar   DeclKind = "var"
	DeclType  DeclKind = "type"
	DeclConst DeclKind = "const"
	DeclFile  DeclKind = "file" // whole-file diff (test/data files with no single revived symbol)
)

type Entry struct {
	Name     string   `yaml:"name"`
	Kind     DeclKind `yaml:"kind,omitempty"` // "func" (default), "var", "type", or "const"
	Original *FuncRef `yaml:"original,omitempty"`
	Current  FuncRef  `yaml:"current"`
	CoreGeth *FuncRef `yaml:"core_geth,omitempty"`
	Notes    string   `yaml:"notes,omitempty"`
	Reviewed bool     `yaml:"reviewed,omitempty"` // suppress ⚠️ icon when core-geth diff is intentional and clear
	Feature  string   `yaml:"feature,omitempty"`  // tag for cross-cutting features (e.g. "MESS") — excluded from PoW mapping, shown on feature page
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
	Branch  string          `yaml:"branch"`
	Base    string          `yaml:"base"`
	Changes []VersionChange `yaml:"changes,omitempty"`
}

// VersionChange explains why a file's ETC patch changed since the previous
// version; Version Comparison shows it next to the file.
type VersionChange struct {
	Path string `yaml:"path"`
	Kind string `yaml:"kind"` // see versionChangeKinds
	Note string `yaml:"note"`
}

// versionChangeKinds labels the reasons a patch changes between versions.
var versionChangeKinds = map[string]string{
	"fix":      "🐛 fix",
	"upstream": "🔼 upstream",
	"restored": "🔄 restored",
	"feature":  "✨ feature",
	"cleanup":  "🧹 cleanup",
	"test":     "🧪 test",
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

// extPointIdentifierTokens splits an extension-point name into identifier-ish
// tokens to search for near its claimed anchor, e.g. "Rules.IsEIP160" ->
// ["Rules", "IsEIP160"], "handler.isPow (field)" -> ["handler", "isPow"],
// "London-without-EIP1559 baseFee=0" -> ["London", "without", "EIP1559",
// "baseFee"]. A trailing parenthetical annotates the kind (e.g. "(field)"),
// not the identifier, so it's dropped before splitting. Go identifiers never
// contain '-' or '=', so hyphenated/descriptive names split cleanly into their
// component words; very short or purely numeric fragments are dropped since
// they're too generic to mean anything found nearby.
func extPointIdentifierTokens(name string) []string {
	if i := strings.Index(name, "("); i != -1 {
		name = name[:i]
	}
	var tokens []string
	for _, part := range strings.FieldsFunc(name, func(r rune) bool {
		return r == '.' || r == ' ' || r == ',' || r == '-' || r == '='
	}) {
		part = strings.TrimSpace(part)
		if len(part) < 3 {
			continue // too short/generic (e.g. "0", "an") to search for meaningfully
		}
		if _, err := strconv.Atoi(part); err == nil {
			continue // purely numeric, not an identifier
		}
		tokens = append(tokens, part)
	}
	return tokens
}

// validateExtPointAnchor is a heuristic sanity check for extension-points.yaml
// entries: it looks for a token from the point's name within a small margin of
// its claimed `lines:` anchor in the host file, to catch anchors that drifted
// from a stale line number after an edit. It only ever WARNs to stderr — never
// fails the build — since the heuristic can false-positive (e.g. a generically
// named point whose identifier doesn't literally appear near the anchor).
func validateExtPointAnchor(repoRoot string, pt ExtPoint) {
	if pt.Lines == "" {
		return
	}
	src, err := os.ReadFile(filepath.Join(repoRoot, pt.File))
	if err != nil {
		return // missing file is handled elsewhere
	}
	tokens := extPointIdentifierTokens(pt.Name)
	if len(tokens) == 0 {
		return
	}
	lines := strings.Split(string(src), "\n")
	const margin = 10
	for _, group := range strings.Split(pt.Lines, ",") {
		parts := strings.SplitN(strings.TrimSpace(group), "-", 2)
		start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			continue
		}
		end := start
		if len(parts) == 2 {
			if e, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
				end = e
			}
		}
		lo, hi := start-margin, end+margin
		if lo < 1 {
			lo = 1
		}
		if hi > len(lines) {
			hi = len(lines)
		}
		for _, tok := range tokens {
			for i := lo; i <= hi; i++ {
				if strings.Contains(lines[i-1], tok) {
					return // found near the anchor — looks legitimate
				}
			}
		}
	}
	log.Printf("WARN: extension point %q claims %s:%s but no identifier token found within %d lines of the anchor", pt.Name, pt.File, pt.Lines, margin)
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

// declLineRange returns the 1-based line range (doc comment through end) of a
// declaration in src, for building GitHub line-range links (#Lstart-Lend).
func declLineRange(src []byte, kind DeclKind, name, receiver string) (start, end int, ok bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return 0, 0, false
	}
	lineOf := func(p token.Pos) int { return fset.Position(p).Line }
	for _, decl := range f.Decls {
		if kind == DeclFunc || kind == "" {
			fn, isFn := decl.(*ast.FuncDecl)
			if !isFn || fn.Name.Name != name {
				continue
			}
			if receiver == "" {
				if fn.Recv != nil {
					continue
				}
			} else if fn.Recv == nil || len(fn.Recv.List) == 0 || receiverTypeName(fn.Recv.List[0].Type) != receiver {
				continue
			}
			s := lineOf(fn.Pos())
			if fn.Doc != nil {
				s = lineOf(fn.Doc.Pos())
			}
			return s, lineOf(fn.End()), true
		}
		gd, isGd := decl.(*ast.GenDecl)
		if !isGd {
			continue
		}
		for _, spec := range gd.Specs {
			matched := false
			switch sp := spec.(type) {
			case *ast.TypeSpec:
				matched = kind == DeclType && sp.Name.Name == name
			case *ast.ValueSpec:
				for _, id := range sp.Names {
					if (kind == DeclVar || kind == DeclConst) && id.Name == name {
						matched = true
					}
				}
			}
			if matched {
				s := lineOf(gd.Pos())
				if gd.Doc != nil {
					s = lineOf(gd.Doc.Pos())
				}
				return s, lineOf(gd.End()), true
			}
		}
	}
	return 0, 0, false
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
	case DeclFile:
		return string(src), nil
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

// symbolDefPattern builds a coarse grep -E pattern matching a top-level Go
// definition of `name` (func/method/type/var/const), used by the originality check
// to flag entries marked new (no origin) whose symbol actually exists upstream/core-geth.
func symbolDefPattern(kind DeclKind, name, receiver string) string {
	switch kind {
	case DeclType:
		return fmt.Sprintf(`^type %s[ \t]`, name)
	case DeclVar, DeclConst:
		return fmt.Sprintf(`(^|[ \t])%s[ \t]+([A-Za-z*[]|=)`, name)
	default: // func / method
		if receiver != "" {
			return fmt.Sprintf(`func \([^)]*%s\) %s\(`, receiver, name)
		}
		return fmt.Sprintf(`func %s\(`, name)
	}
}

// symbolDefinedInRef reports whether `pattern` matches any Go file in the given git ref.
func symbolDefinedInRef(repoRoot, ref, pattern string) bool {
	cmd := exec.Command("git", "grep", "-lE", pattern, ref, "--", "*.go")
	cmd.Dir = repoRoot
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out)) != ""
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

// splitOwnerRepo splits a "owner/repo" GitHub slug (mapping.Repo) into its two
// parts, e.g. for building the owner-specific GitHub Pages URL.
func splitOwnerRepo(repoSlug string) (owner, repo string) {
	parts := strings.SplitN(repoSlug, "/", 2)
	if len(parts) != 2 {
		return repoSlug, ""
	}
	return parts[0], parts[1]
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
// changedLines returns the added and removed lines of a diff, without its file
// headers: two patches with the same changed lines differ only in context or
// line positions.
func changedLines(diff string) string {
	var out []string
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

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

// htmlEsc escapes a string for safe inclusion in HTML table cells.
func htmlEsc(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

// lcsMatch returns, for each line in b, the index of the matching line in a (or -1),
// computed via LCS so matches are strictly increasing in both sequences.
func lcsMatch(a, b []string) []int {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	match := make([]int, m)
	for j := range match {
		match[j] = -1
	}
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			match[j] = i
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			i++
		} else {
			j++
		}
	}
	return match
}

// tokenize splits a line into identifier/number tokens for similarity comparison.
func tokenize(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_')
	})
}

// lineSimilarity returns a token-overlap ratio in [0,1]: shared tokens over the larger
// token count. High for adapted lines (same statement, different receiver/message/order).
func lineSimilarity(a, b string) float64 {
	ta, tb := tokenize(a), tokenize(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	count := map[string]int{}
	for _, t := range tb {
		count[t]++
	}
	common := 0
	for _, t := range ta {
		if count[t] > 0 {
			count[t]--
			common++
		}
	}
	n := len(ta)
	if len(tb) > n {
		n = len(tb)
	}
	return float64(common) / float64(n)
}

type threeRow struct {
	G                  string
	Class              string // common, purge, upstream, coregeth, fork
	Adapted            bool   // origin inferred by similarity (2nd pass), not an exact match — shown as ≈
	PLineNo, ULineNo   int    // 1-based line in the upstream pre-purge / current origin file (0 = none)
	CGLineNo           int    // 1-based line in the core-geth file (0 = none)
	LinkStart, LinkEnd int    // origin line range for the run's source link (0 = no link on this row)
}

// threeWayAlign classifies each getc line by origin (pre-purge / upstream / both /
// fork-only), recording the matching origin line numbers. Consecutive same-origin
// lines are grouped into runs; the run's first row carries a link to the whole range.
func threeWayAlign(p, g, u, cg []string, pStart, uStart, cgStart int) []threeRow {
	// Match ignoring indentation: revived code moved to another nesting level
	// (a block extracted into its own function) is still literal.
	trim := func(xs []string) []string {
		out := make([]string, len(xs))
		for i, x := range xs {
			out[i] = strings.TrimSpace(x)
		}
		return out
	}
	tg := trim(g)
	pg := lcsMatch(trim(p), tg)   // g index -> p index or -1
	ug := lcsMatch(trim(u), tg)   // g index -> u index or -1
	cgg := lcsMatch(trim(cg), tg) // g index -> core-geth index or -1
	rows := make([]threeRow, 0, len(g))
	for gi := 0; gi < len(g); gi++ {
		if strings.TrimSpace(g[gi]) == "" {
			// A blank line carries no provenance — leave it uncoloured and unlinked
			// rather than matching it to some blank line in an origin.
			rows = append(rows, threeRow{G: g[gi], Class: "blank"})
			continue
		}
		pi, ui, ci := pg[gi], ug[gi], cgg[gi]
		row := threeRow{G: g[gi], Class: "fork"}
		switch {
		case pi >= 0 && ui >= 0:
			row.Class, row.PLineNo, row.ULineNo = "common", pStart+pi, uStart+ui
		case pi >= 0:
			row.Class, row.PLineNo = "purge", pStart+pi
		case ui >= 0:
			row.Class, row.ULineNo = "upstream", uStart+ui
		case ci >= 0:
			// Not in upstream (pre-purge or current), but present in core-geth: the
			// fork adopted this from core-geth, not invented it. Distinct from fork-only.
			row.Class, row.CGLineNo = "coregeth", cgStart+ci
		}
		rows = append(rows, row)
	}
	// Second pass: a "fork" CODE line that closely matches a line in an origin was adapted
	// from it (different receiver/message, or reordered so the LCS missed it), not invented.
	// Re-attribute it (marked ≈/adapted, linked to the closest origin line) so provenance
	// reflects where the decision came from. Comments and blanks stay fork (cosmetic).
	bestSim := func(line string, src []string) (float64, int) {
		best, bestIdx := 0.0, -1
		for i, s := range src {
			if r := lineSimilarity(line, s); r > best {
				best, bestIdx = r, i
			}
		}
		return best, bestIdx
	}
	const simThreshold = 0.6
	for i := range rows {
		if rows[i].Class != "fork" {
			continue
		}
		t := strings.TrimSpace(rows[i].G)
		// Skip blanks, comments, and symbol declarations. A `func (e *ETCEngine) …` or
		// `type …` line declares a fork symbol: it can't "come from" pre-purge/core-geth
		// even when structurally similar to the upstream signature, so it stays fork.
		if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "func ") || strings.HasPrefix(t, "type ") {
			continue
		}
		if r, idx := bestSim(rows[i].G, p); r >= simThreshold {
			rows[i].Class, rows[i].Adapted, rows[i].PLineNo = "purge", true, pStart+idx
		} else if r, idx := bestSim(rows[i].G, u); r >= simThreshold {
			rows[i].Class, rows[i].Adapted, rows[i].ULineNo = "upstream", true, uStart+idx
		} else if r, idx := bestSim(rows[i].G, cg); r >= simThreshold {
			rows[i].Class, rows[i].Adapted, rows[i].CGLineNo = "coregeth", true, cgStart+idx
		}
	}
	// Group consecutive same-origin lines (with contiguous origin line numbers) into
	// runs; only the first row of each run gets a link, pointing at the whole range.
	originLine := func(r threeRow) int {
		switch r.Class {
		case "purge":
			return r.PLineNo
		case "upstream":
			return r.ULineNo
		case "coregeth":
			return r.CGLineNo
		}
		return 0
	}
	for i := 0; i < len(rows); i++ {
		ln := originLine(rows[i])
		if ln == 0 {
			continue
		}
		if i > 0 && rows[i-1].Class == rows[i].Class && rows[i-1].Adapted == rows[i].Adapted && originLine(rows[i-1]) == ln-1 {
			continue // continuation of the current run
		}
		end := ln
		for j := i + 1; j < len(rows); j++ {
			if rows[j].Class == rows[i].Class && rows[j].Adapted == rows[i].Adapted && originLine(rows[j]) == end+1 {
				end = originLine(rows[j])
			} else {
				break
			}
		}
		rows[i].LinkStart, rows[i].LinkEnd = ln, end
	}
	// Drop trailing blank rows (artifacts of declaration extraction).
	for len(rows) > 0 && rows[len(rows)-1].Class == "blank" {
		rows = rows[:len(rows)-1]
	}
	return rows
}

// renderThreeWay renders getc as a single coloured column (origin shown by line
// colour). Each run of pre-purge / upstream lines carries one discreet ↗ on its
// first line, linking to that line range in the official source on GitHub.
func renderThreeWay(rows []threeRow, pURL, uURL, cgURL string) string {
	// Only show legend entries for colours that actually appear in this diff.
	seen := map[string]bool{}
	hasAdapted := false
	for _, r := range rows {
		seen[r.Class] = true
		if r.Adapted {
			hasAdapted = true
		}
	}
	var b strings.Builder
	b.WriteString(`<div class="tw-legend">`)
	if seen["purge"] {
		b.WriteString(`<span class="l-purge">pre-purge</span>`)
	}
	if seen["upstream"] {
		b.WriteString(`<span class="l-up">upstream</span>`)
	}
	if seen["common"] {
		b.WriteString(`<span class="l-com">common</span>`)
	}
	if seen["coregeth"] {
		b.WriteString(`<span class="l-cg">core-geth</span>`)
	}
	if hasAdapted {
		b.WriteString(`<span class="l-adapted">≈ adapted (origin inferred by similarity)</span>`)
	}
	if seen["fork"] {
		b.WriteString(`<span class="l-fork">fork-only</span>`)
	}
	b.WriteString(`</div>` + "\n")
	b.WriteString(`<div class="tw-code"><div class="tw-inner">` + "\n")
	for _, r := range rows {
		link := ""
		if r.LinkStart > 0 {
			url := pURL
			if r.Class == "upstream" {
				url = uURL
			}
			if r.Class == "coregeth" {
				url = cgURL
			}
			if url != "" {
				href := fmt.Sprintf("%s#L%d", url, r.LinkStart)
				rng := fmt.Sprintf("origin line %d", r.LinkStart)
				if r.LinkEnd > r.LinkStart {
					href = fmt.Sprintf("%s#L%d-L%d", url, r.LinkStart, r.LinkEnd)
					rng = fmt.Sprintf("origin lines %d–%d", r.LinkStart, r.LinkEnd)
				}
				if r.Adapted {
					link = fmt.Sprintf(`<a class="src approx" href="%s" title="closest match — %s (inferred by similarity, not exact)">≈</a>`, href, rng)
				} else {
					link = fmt.Sprintf(`<a class="src" href="%s" title="%s">↗</a>`, href, rng)
				}
			}
		}
		// Render tabs as spaces: tab-stops after the gutter render and copy
		// inconsistently across browsers; fixed-width spaces always align.
		g := strings.ReplaceAll(htmlEsc(r.G), "\t", "    ")
		if g == "" {
			g = " "
		}
		cls := r.Class
		if r.Adapted {
			cls += " adapted"
		}
		b.WriteString(fmt.Sprintf("<div class=\"%s\"><span class=\"mk\">%s</span>%s</div>\n", cls, link, g))
	}
	b.WriteString("</div></div>\n")
	return b.String()
}

func slug(s string) string {
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, ".", "-")
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "(", "")
	s = strings.ReplaceAll(s, ")", "")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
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
	// Remove parentheses and commas (not URL-friendly)
	s = strings.Map(func(r rune) rune {
		if r == '(' || r == ')' || r == ',' {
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
// Subsystem classification — the primary navigation axis
// ============================================================================
//
// Every change (revived symbol, in-place edit, or new file) is filed under one
// canonical subsystem, derived from its code location. This replaces the old
// split between "PoW Code Mapping" (by data source) and "File Changes": the
// reader navigates by subsystem; nature (revived/in-place/new) and granularity
// (symbol/file) become attributes, not silos. The path→subsystem table below was
// validated to classify 100% of documented files plus every file the fork
// touches vs upstream (0 unclassified).

// canonicalSubsystems is the display/navigation order of the subsystem axis.
var canonicalSubsystems = []string{
	"Consensus & Ethash",
	"Total Difficulty (TD)",
	"Core & EVM",
	"Sync & Downloader",
	"eth Protocol",
	"Eth Service",
	"Miner",
	"MESS",
	"RPC & API",
	"CLI, Config & Genesis",
	"Build & Meta",
}

// subsystemPrefixRules maps a path prefix to a canonical subsystem. Order is
// significant: more specific prefixes must precede the generic ones.
var subsystemPrefixRules = []struct{ prefix, subsystem string }{
	{"params/protocol_params_etc", "Consensus & Ethash"},
	{"consensus/misc", "Core & EVM"}, // eip1559 base-fee gate
	{"consensus/", "Consensus & Ethash"},
	{"metrics/", "Consensus & Ethash"}, // forced hashrate meter (meter_forced.go)
	{"eth/fetcher", "Sync & Downloader"},
	{"eth/downloader", "Sync & Downloader"},
	{"eth/sync", "Sync & Downloader"},
	{"eth/protocols", "eth Protocol"},
	{"eth/peerset", "eth Protocol"},
	{"eth/gasprice", "RPC & API"},
	{"eth/api", "RPC & API"},
	{"eth/", "Eth Service"},
	{"miner/", "Miner"},
	{"cmd/devp2p", "eth Protocol"}, // devp2p eth-protocol test suite
	{"cmd/", "CLI, Config & Genesis"},
	{"core/genesis_etc", "CLI, Config & Genesis"},
	{"core/genesis_hash_etc", "CLI, Config & Genesis"},
	{"core/coregeth_migration", "CLI, Config & Genesis"},
	{"core/forkid", "CLI, Config & Genesis"},
	{"core/vm", "Core & EVM"},
	{"core/state", "Core & EVM"}, // state + state_transition
	{"core/types", "Core & EVM"},
	{"core/evm.go", "Core & EVM"},
	{"tests/", "Core & EVM"}, // execution-spec harness
	{"core/chain_makers", "Core & EVM"},
	{"core/txpool", "Core & EVM"},
	{"core/rawdb", "Total Difficulty (TD)"},
	{"core/blockchain", "Total Difficulty (TD)"},
	{"core/headerchain", "Total Difficulty (TD)"},
	{"core/forkchoice", "Total Difficulty (TD)"},
	{"core/genesis", "Total Difficulty (TD)"},
	{"core/events", "Total Difficulty (TD)"},
	{"params/", "CLI, Config & Genesis"},
	{"internal/ethapi", "RPC & API"},
	{"internal/traceapi", "RPC & API"},
	{"graphql/", "RPC & API"},
	{"ethstats/", "RPC & API"},
	{"node/", "Eth Service"},
	{"go.mod", "Build & Meta"},
	{"go.sum", "Build & Meta"},
	{"version/", "Build & Meta"},
	{"README", "Build & Meta"},
	{".github", "Build & Meta"},
	{".gitignore", "Build & Meta"},
	{"build/", "Build & Meta"},
}

// subsystemFor returns the canonical subsystem for a file path, or "" if none
// matches (which the coverage check surfaces as an unclassified gap).
func subsystemFor(path string) string {
	// MESS spans core/ and eth/, so it's matched by name, not prefix.
	if strings.Contains(path, "blockchain_mess") || strings.Contains(path, "sync_mess") {
		return "MESS"
	}
	for _, r := range subsystemPrefixRules {
		if strings.HasPrefix(path, r.prefix) {
			return r.subsystem
		}
	}
	return ""
}

// subsystemSlug builds the page/URL slug for a subsystem (e.g. "subsystem-total-difficulty-td").
func subsystemSlug(name string) string {
	return "subsystem-" + categorySlug(name)
}

// entrySubsystem returns the subsystem a pow-mapping entry belongs to: its explicit
// feature tag (e.g. "MESS") if set, else derived from its current file path.
func entrySubsystem(e Entry) string {
	if e.Feature != "" {
		return e.Feature
	}
	return subsystemFor(e.Current.File)
}

// fileClass buckets a touched file for the coverage view: production "code",
// "test" (_test.go), fixture "data" (testdata/JSON/RLP), or "ci" (workflows, build).
func fileClass(path string) string {
	switch {
	case strings.Contains(path, "/testdata/") || strings.HasSuffix(path, ".json") || strings.HasSuffix(path, ".rlp"):
		return "data"
	case strings.HasSuffix(path, "_test.go"):
		return "test"
	case strings.HasPrefix(path, ".github") || path == ".gitignore" || strings.HasPrefix(path, "build/") || strings.HasSuffix(path, ".sh"):
		return "ci"
	default:
		return "code"
	}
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
The PoW code these symbols map back to was removed upstream across several PRs — see **[Upstream Purges & Sources](upstream-purges.md)** for the full list and what each ` + "`" + `purgeN` + "`" + ` source references.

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

{{if gt .Failed 0 -}}
{{if .IsMkdocs -}}
!!! danger "{{.Failed}} test(s) failing in CI"
    This build has {{.Failed}} failing test(s) in the CI run that produced it — investigate
    before treating this documentation snapshot as validated.
{{else -}}
> **⚠️ {{.Failed}} test(s) failing in CI** — investigate before treating this documentation
> snapshot as validated.
{{end}}
{{end -}}
## Summary

| | Count |
|---|------:|
| Passing | {{if .CIAvailable}}**{{.Passing}}**{{else}}*not available for this build*{{end}} |
{{if .CIAvailable -}}
| Failed | **{{.Failed}}** |
{{end -}}
| Skipped | {{.Skipped}} |
| Total | {{if .CIAvailable}}{{.Total}}{{else}}*not available*{{end}} |

{{if .PassingSuites -}}
## Protocol Test Suites

Tests run against a PoW test node (ethash ModeFake, ETH/68) with
testdata generated by ` + "`" + `hivechain --lastfork berlin` + "`" + ` (ethash, no TTD).

> **Coverage limitation:** the testdata only exercises forks **up to Berlin** (EIP-2930 access
> lists). It does **not** exercise the ETC-specific **Mystique** (London without EIP-1559) or
> **Spiral** code paths — validating those needs tests beyond this suite.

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
| File | [` + "`" + `{{.CurrentFile}}` + "`" + `]({{.CurrentLink}}) |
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
| File | {{.OrigFileDisplay}} | [` + "`" + `{{.CurrentFile}}` + "`" + `]({{.CurrentLink}}) |
| Symbol | ` + "`" + `{{.OrigFuncDisplay}}` + "`" + ` | ` + "`" + `{{.CurrFuncDisplay}}` + "`" + ` |
| Ref | {{.OrigCommitDisplay}} | ` + "`" + `{{.Branch}}` + "`" + ` |

{{if .Notes -}}
> {{.Notes}}

{{end -}}
{{if .ThreeWayHTML -}}
### 3-way merge — purge → getc ← upstream

{{.ThreeWayHTML}}
{{else if .DiffText -}}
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
[← {{.BackLabel}}]({{.BackLink}})
`))

// ============================================================================
// Templates — Fork Home (new Home.md)
// ============================================================================

var forkHomeTmpl = template.Must(template.New("forkhome").Parse(`# Go Ethereum Classic

**go-ethereum-classic (getc)** is a full Proof-of-Work node for Ethereum Classic,
built as a thin fork of [go-ethereum](https://github.com/ethereum/go-ethereum).
Upstream removed PoW during the transition to Proof-of-Stake; getc revives it by
transplanting the deleted code from just before each
[upstream purge]({{.PurgesLink}}), kept in sibling ` + "`" + `_pow.go` + "`" + ` / ` + "`" + `_etc.go` + "`" + ` files so the
fork tracks upstream with minimal rebase friction (see [Fork Architecture]({{.ArchitectureLink}})).

Branch [` + "`" + `{{.Branch}}` + "`" + `](https://github.com/{{.Repo}}/tree/{{.Branch}})
· Commit [` + "`" + `{{.CommitShort}}` + "`" + `](https://github.com/{{.Repo}}/commit/{{.CommitFull}})
· Base [` + "`" + `go-ethereum/{{.BaseTag}}` + "`" + `](https://github.com/ethereum/go-ethereum/releases/tag/{{.BaseTag}})

## Where to look

| If you want to… | Go to |
|-----------------|-------|
| Understand how the fork is structured | [Fork Architecture]({{.ArchitectureLink}}) |
| See which upstream PRs removed PoW, and what ` + "`" + `purgeN` + "`" + ` means | [Upstream Purges & Sources]({{.PurgesLink}}) |
| Browse every change by subsystem | [Code Changes]({{.CodeChangesLink}}) |
| Check what's covered vs upstream (and what isn't) | [Coverage]({{.CoverageLink}}) |
| Read about ETC-specific behavior | [ECIP-1017]({{.ECIP1017Link}}) · [MESS]({{.MESSLink}}) · [Forks & ECIPs]({{.ForksLink}}) |
| See where the fork hooks into upstream files | [Extension Points]({{.ExtPointsLink}}) |
| Check test status | [Test Status]({{.TestStatusLink}}) |

## How the changes are organized

Every change is filed under one **subsystem** and tagged by **nature**:

- 🔄 **revived** — code upstream deleted, transplanted back from just before the [purge]({{.PurgesLink}}); the diff is against that pre-purge origin, so you can verify the transplant is faithful.
- ✏️ **in-place** — an upstream file the fork edits directly; the diff is against the current upstream base.
- 🆕 **new** — fork-only files with no upstream pedigree; the highest-scrutiny changes.

Start at **[Code Changes]({{.CodeChangesLink}})** for the per-subsystem index, or **[Coverage]({{.CoverageLink}})** to see every file touched vs upstream and whether it's documented.
{{if .HasVersionComparison -}}
[Version Comparison]({{.VersionCompLink}}) shows how the ETC patches *evolved* from the previous release ({{.PrevBase}} → {{.BaseTag}}).
{{end}}
## Summary

| Metric | Value |
|--------|------:|
| Commits | {{.TotalCommits}} |
| Files changed | {{.TotalFiles}} ({{.NewFiles}} new, {{.ModifiedFiles}} modified) |
| Lines added | **+{{.TotalAdded}}** |
| Lines removed | **-{{.TotalRemoved}}** |
| **Functional code Δ** | **+{{.FuncAdded}} -{{.FuncRemoved}}** |
| Modified upstream files | **+{{.ModifiedFilesAdded}} -{{.ModifiedFilesRemoved}}** |
| Extension points | [{{.ExtPointsTotal}}]({{.ExtPointsLink}}) |

> **Functional code Δ** counts only Go production + test code. The far larger *Lines removed*
> above is dominated by regenerated ` + "`" + `cmd/devp2p/internal/ethtest` + "`" + ` fixtures (~25k lines of
> testdata JSON for the PoW chain), not functional changes.

## Commits

| # | Commit | Description | Files | +/- |
|--:|--------|-------------|------:|----:|
{{range .Commits -}}
| {{.Number}} | [` + "`" + `{{.Hash}}` + "`" + `](https://github.com/{{$.Repo}}/commit/{{.Hash}}) | {{.Subject}} | {{.Files}} | **+{{.Added}} -{{.Removed}}** |
{{end}}
## Changes by subsystem

Each subsystem page lists its revived / in-place / new changes, with the coverage gap at the foot.

| Subsystem | 🔄 Revived | ✏️ In-place | 🆕 New |
|-----------|----------:|-----------:|-------:|
{{range .Subsystems -}}
| [{{.Name}}]({{.Link}}) | {{.Revived}} | {{.InPlace}} | {{.New}} |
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

## Network activation

MESS shipped as a temporary safety measure, not a permanent consensus rule, so it is
**not part of the [fork ID](etc-forks.md)** — core-geth classifies ECBP-1100 as a
cross-compatible transition rather than a hard fork, so it never enters the forkid
block list. In go-ethereum-classic it is configured **only for Classic mainnet**
(` + "`" + `params/config_etc.go` + "`" + `):

| Network | MESS activated | MESS deactivated |
|---------|---------------:|-----------------:|
| Classic (mainnet) | 11,380,000 (09 Oct 2020) | 19,250,000 (31 Jan 2024, with the Spiral hard fork) |
| Mordor (testnet) | *not configured* | *not configured* |

[ECIP-1110](https://ecips.ethereumclassic.org/ECIPs/ecip-1110) ties MESS deactivation to the
Spiral activation block (19,250,000), which Ethereum Classic announced for 31 Jan 2024.

> **Mordor divergence (intentional):** getc's ` + "`" + `MordorChainConfig` + "`" + ` leaves ` + "`" + `ECBP1100Transition` + "`" + ` /
> ` + "`" + `ECBP1100DeactivateTransition` + "`" + ` **unset**, so ` + "`" + `IsECBP1100` + "`" + ` is always false on Mordor — a
> deliberate divergence from core-geth. This does **not** affect syncing or block validity: MESS
> is a **fork-choice / reorg policy** (it only vetoes deep reorgs against a competing chain via
> ` + "`" + `reorgFilter` + "`" + `), never a block-validity rule, and it is only active once a node is already
> synced — not during catch-up. Mordor replays to the same canonical chain with or without it.
> The only thing getc forgoes is MESS's deep-reorg protection during the elapsed
> 2,380,000 → 10,400,000 window.

> Note: MESS activated at **11,380,000** — distinct from **Etchash (ECIP-1099)** at
> **11,700,000**. Etchash *is* a consensus fork (it changes the PoW DAG) and counts
> toward the fork ID, which is why it appears in the [fork list](etc-forks.md) and MESS does not.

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
          → if unresolved (no ancestor / missing header) → REJECT + log (fail-closed)
      → ecbp1100(): antigravity polynomial check
          → REJECT (errReorgFinality) + log, or ALLOW
` + "```" + `

Note the **fail-closed** stance: if the common ancestor cannot be resolved, MESS rejects the
reorg rather than allowing it — a reorg it cannot verify is exactly the case MESS exists to
guard. (core-geth propagates the same error in its equivalent ` + "`" + `ForkChoice.ReorgNeeded` + "`" + `.)

### Activation lifecycle

` + "```" + `
chainSyncer loop  [eth/sync_pow.go]            — on sync done / when already synced
  → checkMESSActivation()                      [eth/sync_mess.go]
      enable:  !enabled && shouldEnableMESS() && peers ≥ 5  → EnableMESS(true,  "synced")
      disable: enabled && peers < 5                         → EnableMESS(false, "low peers")
      shouldEnableMESS() = !messForceDisable && (messForceEnable || IsECBP1100(head))

messSafetyLoop  [eth/sync_mess.go]             — separate ticker, 30 × blocktime ≈ 6.5 min (ECIP-1100)
  → if enabled && head stale → EnableMESS(false, "stale head")
` + "```" + `

## Dedicated Files

These files are **entirely new and exist only for MESS**. Files that MESS merely *hooks
into* — like the revived ` + "`" + `core/forkchoice_pow.go` + "`" + ` — are shown under **Fork Choice** below,
not here.

| File | Description | Changed |
|------|-------------|-------:|
{{range .DedicatedList -}}
| [` + "`" + `{{.File}}` + "`" + `]({{.FileLink}}){{if .DiffLink}} · [diff]({{.DiffLink}}){{end}} | {{.Description}} | **+{{.Added}} -{{.Removed}}** |
{{end}}
{{if .PowEntries -}}
## Fork Choice — revived, with the MESS hook

` + "`" + `core/forkchoice_pow.go` + "`" + ` is **not** a MESS-only file: it transplants back the pre-purge
total-difficulty fork choice that [upstream removed with TD](upstream-purges.md). MESS only
**adds a hook** here — the ` + "`" + `reorgFilter` + "`" + ` / ` + "`" + `reorgAllowed` + "`" + ` callback that lets the MESS
algorithm veto a reorg. The symbols below are that revived fork choice (full picture in the
[Total Difficulty](subsystem-total-difficulty-td.md) subsystem); the MESS algorithm itself
lives in ` + "`" + `core/blockchain_mess.go` + "`" + `.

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
// Templates — ECIP-1017 Feature Page
// ============================================================================

var ecip1017PageTmpl = template.Must(template.New("ecip1017").Parse(`# ECIP-1017 — Era-Based Monetary Policy

[ECIP-1017](https://ecips.ethereumclassic.org/ECIPs/ecip-1017) defines Ethereum
Classic's fixed, disinflationary monetary policy — the core economic difference
from Ethereum. The block reward steps down by 20% at fixed intervals called
*eras*, giving ETC a capped, predictable emission curve.

| Metric | Value |
|--------|------:|
| Era length | 5,000,000 blocks |
| Era 0 reward | 5 ETC |
| Reduction per era | 20% (× 4/5) |
| Dedicated files | {{.DedicatedFiles}} |

## Reward schedule

Each era spans ` + "`" + `ECIP1017EraRounds` + "`" + ` (5,000,000) blocks. The reward for era *n*
is 5 ETC × (4/5)ⁿ:

| Era | Block range | Block reward |
|----:|-------------|-------------:|
| 0 | 1 – 5,000,000 | 5 ETC |
| 1 | 5,000,001 – 10,000,000 | 4 ETC |
| 2 | 10,000,001 – 15,000,000 | 3.2 ETC |
| 3 | 15,000,001 – 20,000,000 | 2.56 ETC |
| 4 | 20,000,001 – 25,000,000 | 2.048 ETC |
| n | … | 5 × 0.8ⁿ ETC |

## Uncle & nephew rewards

- **Era 0** uses Ethereum's distance formula: an uncle earns (8 − (H − U)) / 8 × reward.
- **Era 1+** fixes the uncle reward at 1/32 of the era block reward.
- The **nephew** (the miner that includes an uncle) earns 1/32 of the block reward in every era.

## Implementation

` + "```" + `
block finalized → ETCEngine.Finalize                  [consensus/etc/engine.go]
  → accumulateRewardsETC(config, state, header, uncles)
    → era    = getBlockEra(number, ECIP1017EraRounds)   // (number-1) / eraRounds
    → reward = getBlockWinnerRewardByEra(era)            // 5 ETC × (4/5)^era
    → credit coinbase with block reward + 1/32 per included uncle (nephew)
    → credit each uncle coinbase (era-0 distance formula, else fixed 1/32)
` + "```" + `

## Dedicated Files

| File | Description | Changed |
|------|-------------|-------:|
{{range .DedicatedList -}}
| [` + "`" + `{{.File}}` + "`" + `]({{.FileLink}}){{if .DiffLink}} · [diff]({{.DiffLink}}){{end}} | {{.Description}} | **+{{.Added}} -{{.Removed}}** |
{{end}}

[← Back to Fork Changelog](index.md)
`))

// ============================================================================
// Templates — Migrating from core-geth Feature Page
// ============================================================================

var coregethMigrationPageTmpl = template.Must(template.New("coregeth-migration").Parse(`# Migrating from core-geth

[core-geth](https://github.com/etclabscore/core-geth) is etclabscore's Ethereum Classic
client — a parallel go-ethereum fork with its own configuration surface and on-disk
conventions. A datadir created by core-geth with its **default settings can be adopted
directly by this client — no resync required**.

| Metric | Value |
|--------|------:|
| Resync needed (default ` + "`" + `hashdb` + "`" + ` datadir) | No |
| Resync needed (` + "`" + `--state.scheme=path` + "`" + ` datadir) | Yes — see [State scheme](#state-scheme) below |
| Dedicated files | {{.DedicatedFiles}} |

## Freezer / ancient database

The on-disk freezer (ancient store) layout is identical to core-geth's: every chain
freezer table — headers, bodies, receipts, hashes — uses the same compression settings,
including the ` + "`" + `diffs` + "`" + ` (total-difficulty) table, which both clients store
**uncompressed** (` + "`" + `noSnappy: true` + "`" + ` in ` + "`" + `core/rawdb/ancient_scheme.go` + "`" + `). None of this
format is fork-specific, so a core-geth ancient store opens as-is, with no conversion step.

## Chain config migration

core-geth persists the chain config under the same database key as go-ethereum
(` + "`" + `ethereum-config-<genesisHash>` + "`" + `), but serializes it under different JSON field names —
including the standard Ethereum fork fields (` + "`" + `eip2FBlock` + "`" + ` vs. this client's
` + "`" + `homesteadBlock` + "`" + `, ` + "`" + `eip161FBlock` + "`" + ` vs. ` + "`" + `eip158Block` + "`" + `, …) and the ETC-specific ones
(` + "`" + `ecip1017FBlock` + "`" + ` vs. ` + "`" + `ecip1017Block` + "`" + `, ` + "`" + `ecip1099FBlock` + "`" + ` vs. ` + "`" + `ecip1099Block` + "`" + `, …).

Because ` + "`" + `encoding/json` + "`" + ` silently drops unrecognized fields, reading a core-geth config
with this client's struct leaves ` + "`" + `HomesteadBlock` + "`" + ` — and every ETC-specific field — ` + "`" + `nil` + "`" + `.
Left alone, that partially-parsed config would fail ` + "`" + `ChainConfig.CheckCompatible` + "`" + ` against
the hardcoded genesis and force a rewind to the Homestead block (1,150,000 on Classic),
which in practice means a near-full resync.

` + "`" + `core/coregeth_migration.go` + "`" + ` closes that gap with a **one-shot, idempotent, on-disk
migration** that runs on every startup from ` + "`" + `eth/backend.go` + "`" + `, right after the chain
database is opened but before genesis/chain-config setup:

` + "```" + `
node starts → eth/backend.go New()
  → core.MigrateCoreGethChainConfig(chainDb)          [core/coregeth_migration.go]
      genesisHash = ReadCanonicalHash(db, 0)
      → empty datadir (no genesis yet)                → no-op; SetupGenesisBlock writes a fresh config later
      canonical = canonicalETCChainConfig(genesisHash)  // Classic or Mordor only
      → not a known ETC genesis (ETH, private chain)   → no-op; never touch a config we don't understand
      stored = ReadChainConfig(db, genesisHash)
      → no stored config yet                           → no-op; nothing to migrate
      → stored.HomesteadBlock != nil                    → no-op; already this client's format
      → else: WriteChainConfig(db, genesisHash, canonical)  // rewrite in place + log Warn
` + "```" + `

A ` + "`" + `nil` + "`" + ` ` + "`" + `HomesteadBlock` + "`" + ` is the unambiguous trigger: a config natively written by this
client for a known ETC network always has it set (1,150,000 on Classic, 0 on Mordor), so
its absence can only mean an unmigrated core-geth config. Once the rewrite happens, the
datadir is indistinguishable from one this client created itself and the migration is a
permanent no-op for it from then on. Because it mutates the persisted config rather than
translating it on every read, the migration — and its single call site in
` + "`" + `eth/backend.go` + "`" + ` — can be deleted outright once core-geth support is no longer needed.

## State scheme

core-geth defaults to the hash-based state scheme (` + "`" + `hashdb` + "`" + `), which this client reads
natively — the on-disk scheme is auto-detected and reused, with no conversion step.

{{if .IsMkdocs -}}
!!! warning "` + "`" + `--state.scheme=path` + "`" + ` datadirs are not compatible"
    A core-geth datadir created with ` + "`" + `--state.scheme=path` + "`" + ` (not core-geth's default) uses
    core-geth's ` + "`" + `pathdb` + "`" + ` format, which predates and differs from this client's. That
    datadir is **not** readable by this client and requires a full resync. Only default
    (` + "`" + `hashdb` + "`" + `) core-geth datadirs are adopted as-is.
{{else -}}
> **⚠️ ` + "`" + `--state.scheme=path` + "`" + ` datadirs are not compatible.** A core-geth datadir created
> with ` + "`" + `--state.scheme=path` + "`" + ` (not core-geth's default) uses core-geth's ` + "`" + `pathdb` + "`" + ` format,
> which predates and differs from this client's. That datadir is **not** readable by this
> client and requires a full resync. Only default (` + "`" + `hashdb` + "`" + `) core-geth datadirs are
> adopted as-is.
{{end}}
### Archive nodes

A core-geth archive node on the default scheme keeps working as one: run it with
` + "`" + `--gcmode archive` + "`" + `, and every state is still written to disk.

A **new** datadir uses the path-based scheme, where ` + "`" + `--gcmode archive` + "`" + ` means less than in
core-geth: it indexes the state history but does not extend how much of it is kept, which
stays at the last 90,000 blocks. To keep the whole history, sync from genesis with:

` + "```" + `shell
geth --classic --syncmode full --gcmode archive --history.state 0
` + "```" + `

- Pruned state history cannot be recovered: a node that ran without ` + "`" + `--history.state 0` + "`" + `
  needs a resync from genesis.
- ` + "`" + `eth_getProof` + "`" + ` on historical blocks also needs ` + "`" + `--history.trienode 0` + "`" + ` (v1.17 and later),
  which is disabled by default.

This is go-ethereum's behaviour, unchanged here; see its
[archive node guide](https://geth.ethereum.org/docs/fundamentals/archive).

## Genesis-hash disambiguation

Ethereum Classic and Ethereum mainnet share the same genesis hash, so opening either
datadir without specifying the network could otherwise be misread as the other. Run a
Classic node with ` + "`" + `--classic` + "`" + ` (or ` + "`" + `--mordor` + "`" + ` for the testnet).

As a safety net for embedded use — where the network flag might be missed — **a stored
Classic or Mordor config on disk is honoured over the shared mainnet genesis hash**:
` + "`" + `Genesis.chainConfigOrDefault` + "`" + ` checks ` + "`" + `stored.IsClassic()` + "`" + ` before falling back to
hash-based network resolution (` + "`" + `core/genesis.go` + "`" + `), so a datadir that already carries a
Classic config keeps resolving to Classic even without the flag.

## Dedicated Files

| File | Description | Changed |
|------|-------------|-------:|
{{range .DedicatedList -}}
| [` + "`" + `{{.File}}` + "`" + `]({{.FileLink}}){{if .DiffLink}} · [diff]({{.DiffLink}}){{end}} | {{.Description}} | **+{{.Added}} -{{.Removed}}** |
{{end}}

[← Back to Fork Changelog]({{.HomeLink}})
`))

// ============================================================================
// Fork-table cross-check — etcForksPageTmpl / messPageTmpl vs config_etc.go
// ============================================================================
//
// The activation tables in etcForksPageTmpl and the MESS activation/deactivation
// values in messPageTmpl are literal template constants, not generated from the
// mapping YAML. checkForkTablesAgainstConfig re-derives the same numbers from
// params/config_etc.go at generation time and WARNs if they've drifted apart,
// so a config change that isn't mirrored in the prose doesn't go unnoticed.

// forkTableCheck is one hardcoded {template row, config field(s)} pairing
// verified against params/config_etc.go. Every row in the etcForksPageTmpl
// Classic/Mordor activation tables and the messPageTmpl activation/deactivation
// line names a block number that maps onto one or more config_etc.go fields
// (a handful of rows, like Atlantis/Agharta, cover two fields activated at the
// same block) — none currently has no nameable field, so none is skipped.
type forkTableCheck struct {
	config string   // "ClassicChainConfig" or "MordorChainConfig"
	label  string   // template row label, for the WARN message
	value  int64    // value shown in the template
	fields []string // config_etc.go field(s) expected to carry that value
}

var forkTableChecks = []forkTableCheck{
	// Classic (mainnet) — etcForksPageTmpl activation table
	{"ClassicChainConfig", "Classic Homestead", 1_150_000, []string{"HomesteadBlock"}},
	{"ClassicChainConfig", "Classic Tangerine Whistle", 2_500_000, []string{"EIP150Block"}},
	{"ClassicChainConfig", "Classic Spurious Dragon (pt 1)", 3_000_000, []string{"EIP155Block"}},
	{"ClassicChainConfig", "Classic Gotham", 5_000_000, []string{"ECIP1017Block"}},
	{"ClassicChainConfig", "Classic Defuse Difficulty Bomb", 5_900_000, []string{"ECIP1041Block"}},
	{"ClassicChainConfig", "Classic Atlantis", 8_772_000, []string{"ByzantiumBlock", "EIP158Block"}},
	{"ClassicChainConfig", "Classic Agharta", 9_573_000, []string{"ConstantinopleBlock", "PetersburgBlock"}},
	{"ClassicChainConfig", "Classic Phoenix", 10_500_839, []string{"IstanbulBlock"}},
	{"ClassicChainConfig", "Classic Etchash", 11_700_000, []string{"ECIP1099Block"}},
	{"ClassicChainConfig", "Classic Magneto", 13_189_133, []string{"BerlinBlock"}},
	{"ClassicChainConfig", "Classic Mystique", 14_525_000, []string{"LondonBlock"}},
	{"ClassicChainConfig", "Classic Spiral", 19_250_000, []string{"SpiralBlock"}},
	// Mordor (testnet) — etcForksPageTmpl activation table
	{"MordorChainConfig", "Mordor Homestead..Spurious Dragon", 0, []string{"HomesteadBlock", "EIP150Block", "EIP155Block", "EIP158Block", "ByzantiumBlock"}},
	{"MordorChainConfig", "Mordor Agharta", 301_243, []string{"ConstantinopleBlock", "PetersburgBlock"}},
	{"MordorChainConfig", "Mordor Phoenix", 999_983, []string{"IstanbulBlock"}},
	{"MordorChainConfig", "Mordor Etchash", 2_520_000, []string{"ECIP1099Block"}},
	{"MordorChainConfig", "Mordor Magneto", 3_985_893, []string{"BerlinBlock"}},
	{"MordorChainConfig", "Mordor Mystique", 5_520_000, []string{"LondonBlock"}},
	{"MordorChainConfig", "Mordor Spiral", 9_957_000, []string{"SpiralBlock"}},
	// MESS (messPageTmpl) — Classic-only; Mordor intentionally leaves these unset.
	{"ClassicChainConfig", "MESS activation", 11_380_000, []string{"ECBP1100Transition"}},
	{"ClassicChainConfig", "MESS deactivation", 19_250_000, []string{"ECBP1100DeactivateTransition"}},
}

// parseChainConfigInts parses <repoRoot>/params/config_etc.go and extracts the
// `Field: big.NewInt(N)` assignments (handling `_` digit separators, e.g.
// 19_250_000) from the ClassicChainConfig and MordorChainConfig var
// declarations, keyed by var name then field name.
func parseChainConfigInts(repoRoot string) (map[string]map[string]int64, error) {
	path := filepath.Join(repoRoot, "params", "config_etc.go")
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{"ClassicChainConfig": true, "MordorChainConfig": true}
	result := map[string]map[string]int64{}
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if !want[name.Name] || i >= len(vs.Values) {
				continue
			}
			expr := vs.Values[i]
			if u, ok := expr.(*ast.UnaryExpr); ok { // &ChainConfig{...}
				expr = u.X
			}
			comp, ok := expr.(*ast.CompositeLit)
			if !ok {
				continue
			}
			fields := map[string]int64{}
			for _, elt := range comp.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				call, ok := kv.Value.(*ast.CallExpr)
				if !ok {
					continue
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "NewInt" || len(call.Args) != 1 {
					continue
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.INT {
					continue
				}
				v, err := strconv.ParseInt(strings.ReplaceAll(lit.Value, "_", ""), 10, 64)
				if err != nil {
					continue
				}
				fields[key.Name] = v
			}
			result[name.Name] = fields
		}
		return true
	})
	return result, nil
}

// checkForkTablesAgainstConfig cross-checks the hardcoded fork-activation values
// in etcForksPageTmpl and messPageTmpl against params/config_etc.go. It only
// ever WARNs to stderr — this is a generation-time sanity check, not validation,
// so a parse failure or mismatch never fails the build.
func checkForkTablesAgainstConfig(repoRoot string) {
	configs, err := parseChainConfigInts(repoRoot)
	if err != nil {
		log.Printf("WARN: fork-table cross-check: reading params/config_etc.go: %v", err)
		return
	}
	for _, c := range forkTableChecks {
		fields, ok := configs[c.config]
		if !ok {
			log.Printf("WARN: fork-table cross-check: %s not found in params/config_etc.go", c.config)
			continue
		}
		for _, field := range c.fields {
			got, ok := fields[field]
			if !ok {
				log.Printf("WARN: fork-table cross-check: %s.%s not found in params/config_etc.go (template row %q expects %d)", c.config, field, c.label, c.value)
				continue
			}
			if got != c.value {
				log.Printf("WARN: fork-table cross-check: template row %q shows %d but %s.%s = %d in params/config_etc.go", c.label, c.value, c.config, field, got)
			}
		}
	}
}

// ============================================================================
// Templates — ETC Network Forks Page
// ============================================================================

var etcForksPageTmpl = template.Must(template.New("etcforks").Parse(`# ETC Network Forks & ECIPs

Ethereum Classic shares Ethereum's pre-DAO history, then diverges. This page maps
every fork activation for the networks getc ships with. Values are cross-checked against
` + "`" + `params/config_etc.go` + "`" + ` at generation time.

## Classic (mainnet, chain ID 61)

ETC's defining choice: it did **not** apply the DAO fork — the chain that became
ETC is the original, unforked one (so ` + "`" + `DAOForkBlock` + "`" + ` is nil, which also
excludes it from the Fork ID). It runs perpetual PoW: ` + "`" + `TerminalTotalDifficulty` + "`" + `
is nil and the chain never merges.

| Activation (ETC name) | Block | Upstream equivalent |
|-----------------------|------:|---------------------|
| Homestead | 1,150,000 | Homestead |
| Tangerine Whistle | 2,500,000 | EIP-150 |
| Spurious Dragon (pt 1) | 3,000,000 | EIP-155 |
| Gotham | 5,000,000 | ECIP-1017 era-based issuance |
| Defuse Difficulty Bomb | 5,900,000 | ECIP-1041 (ETC-specific) |
| Atlantis | 8,772,000 | Byzantium + EIP-158 |
| Agharta | 9,573,000 | Constantinople + Petersburg |
| Phoenix | 10,500,839 | Istanbul |
| Etchash | 11,700,000 | ECIP-1099 (60k-epoch DAG) |
| Magneto | 13,189,133 | Berlin |
| Mystique | 14,525,000 | London **without** EIP-1559 |
| Spiral | 19,250,000 | partial Shanghai (no withdrawals) |

Not applied: DAO fork, Muir Glacier, Arrow/Gray Glacier, the merge (TTD).

## Mordor (testnet, chain ID 63)

| Activation (ETC name) | Block | Upstream equivalent |
|-----------------------|------:|---------------------|
| Homestead … Spurious Dragon | 0 | active from genesis |
| Agharta | 301,243 | Constantinople + Petersburg |
| Phoenix | 999,983 | Istanbul |
| Etchash | 2,520,000 | ECIP-1099 (60k-epoch DAG) |
| Magneto | 3,985,893 | Berlin |
| Mystique | 5,520,000 | London without EIP-1559 |
| Spiral | 9,957,000 | partial Shanghai |

ECIP-1017 era length is 2,000,000 blocks on Mordor (5,000,000 on Classic).

## ETC-specific rules worth knowing

- **No DAO fork** — the original-chain identity of ETC.
- **Mystique = London without EIP-1559** — base fee stays zero; the fork renames IsLondon→IsEIP1559 so London opcodes activate without the fee market.
- **Perpetual PoW** — no TTD, no beacon sync.
- **Disinflationary issuance** — block reward −20% per era; see [ECIP-1017](ecip-1017-monetary-policy.md).

## Dedicated Files

| File | Description | Changed |
|------|-------------|-------:|
{{range .DedicatedList -}}
| [` + "`" + `{{.File}}` + "`" + `]({{.FileLink}}){{if .DiffLink}} · [diff]({{.DiffLink}}){{end}} | {{.Description}} | **+{{.Added}} -{{.Removed}}** |
{{end}}

[← Back to Fork Changelog](index.md)
`))

// ============================================================================
// Templates — Fork Architecture Page
// ============================================================================

// ForkArchData feeds the Fork Architecture page (version-specific branch + base tag).
type ForkArchData struct {
	Branch  string
	BaseTag string
}

var forkArchPageTmpl = template.Must(template.New("forkarch").Parse(`# Fork Architecture & Conventions

go-ethereum-classic re-introduces Proof-of-Work to a modern go-ethereum that has
removed it. This page explains how the fork is structured so it can track upstream
with minimal friction.

## Sibling-file convention

PoW/ETC code lives in dedicated sibling files next to the upstream files they
extend, rather than inline in upstream files wherever that can be avoided:

- ` + "`" + `*_pow.go` + "`" + ` — revived Proof-of-Work machinery (miner, downloader, protocol, handler, fetcher, …).
- ` + "`" + `*_etc.go` + "`" + ` — ETC chain specifics (config, bootnodes, protocol params, EVM tweaks).
- ` + "`" + `*_mess.go` + "`" + ` — MESS artificial finality.

Upstream files stay byte-identical wherever possible, so a rebase onto a new
go-ethereum tag only conflicts where upstream itself changed a line the fork also
touched.

## Sibling vs in-place — when each applies

The sibling pattern works cleanly when upstream **removed** a symbol and the fork
**re-adds** it — pure addition, no collision. Examples: the revived
` + "`" + `worker_pow.go` + "`" + `, ` + "`" + `ChainSideEvent` + "`" + `, the uncle logic. These coexist with the modern code.

It does **not** apply when upstream **keeps** a symbol but the fork must **change**
its behavior — e.g. the ethtest client reverting eth/69 back to eth/68. Go won't
let you redefine a method, so those edits are made **in place** and kept minimal.
Build tags would duplicate the whole file and let the variant drift silently, which
is worse for rebases, not better.

## Composition over upstream

The branch ` + "`" + `{{.Branch}}` + "`" + ` is based on the ` + "`" + `{{.BaseTag}}` + "`" + ` release tag, with
the fork's commits on top — roughly one per subsystem, each meant to compile on
its own (see the commit list on the [home page](index.md)).

## How the wiki maps it

- **PoW Code Mapping** — symbol-by-symbol diff of revived code against its pre-purge origin.
- **File diffs / changelog** — file-level changes grouped by subsystem.
- **Version Comparison** — how the ETC patches evolved between releases.

Files **adapted in place** from ` + "`" + `{{.BaseTag}}` + "`" + ` are mapped with ` + "`" + `source: upstream` + "`" + `; files
**revived** from before upstream's PoW purge use ` + "`" + `source: purgeN` + "`" + ` (a pre-purge commit).

[← Back to Fork Changelog](index.md)
`))

// ============================================================================
// Templates — Upstream Purges & Sources Page
// ============================================================================

type PurgesPageData struct {
	Purges      []PurgeRow
	UpstreamRef string     // the `upstream` base release, mentioned in prose (not a table)
	OtherBases  []PurgeRow // non-purge, non-upstream sources — unexpected; shown only as a fallback
}

type PurgeRow struct {
	Name  string
	Ref   string
	PR    int
	Title string
	Desc  string
}

var purgesPageTmpl = template.Must(template.New("purges").Parse(`# Upstream Purges & Sources

go-ethereum removed Proof-of-Work over a series of upstream PRs (the merge and the
cleanup that followed). go-ethereum-classic revives that code by transplanting it
from the commit **just before** each removal. This page is the canonical index of
those purges and the source references used throughout the wiki.

## Sources

Every symbol- and file-level page cites a **Source** in its diff. There are two kinds:

- **A pre-purge commit** (` + "`" + `purgeN` + "`" + `) — used when the fork *revives* code that
  upstream deleted. The diff compares against upstream exactly as it was *immediately
  before* the PR that removed it (the ` + "`" + `~1` + "`" + ` parent of the removal commit) — the
  faithful origin of the transplant. These are the rows in the table below.
- **` + "`" + `upstream` + "`" + ` (` + "`" + `{{.UpstreamRef}}` + "`" + `)** — used when the fork modifies an upstream
  file **in place** instead of reviving a deleted one; the diff then compares against
  the fork's base release. See [Fork Architecture](fork-architecture.md).

## Purges

| Source | Pre-purge ref | Upstream PR | What it removed |
|--------|---------------|-------------|-----------------|
{{range .Purges -}}
| ` + "`" + `{{.Name}}` + "`" + ` | ` + "`" + `{{.Ref}}` + "`" + ` | [#{{.PR}}](https://github.com/ethereum/go-ethereum/pull/{{.PR}}) | {{.Title}} |
{{end}}
{{if .OtherBases}}
## Other sources

Neither a pre-purge commit nor the base release — verify each is not actually a purge
that should be correlated with a removal PR.

| Source | Ref | Note |
|--------|-----|------|
{{range .OtherBases -}}
| ` + "`" + `{{.Name}}` + "`" + ` | ` + "`" + `{{.Ref}}` + "`" + ` | {{.Desc}} |
{{end}}
{{end -}}
[← Back to Fork Changelog](index.md)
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
| … of which only context or line positions | {{.Moved}} |
| Only in {{.PrevBase}} | {{.OnlyInPrev}} |
| Only in {{.CurrBase}} | {{.OnlyInCurr}} |

{{if .Kinds}}*What changed* tags each change: {{range $i, $k := .Kinds}}{{if $i}} · {{end}}{{$k}}{{end}}. {{end}}The tables list only patches whose changes differ; identical patches and those that differ only in context or line positions are folded at the end.


{{if .NewETCFiles -}}
## ETC-Created Files (` + "`" + `_pow.go` + "`" + ` / ` + "`" + `_etc.go` + "`" + `)

| File | Status | {{.PrevBase}} | {{.CurrBase}} |{{if $.Kinds}} What changed |{{end}} Detail |
|------|--------|------:|------:|{{if $.Kinds}}----------------|{{end}}--------|
{{range .NewETCFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{.StatusEmoji}} | +{{.PrevAdded}} -{{.PrevRemoved}} | +{{.CurrAdded}} -{{.CurrRemoved}} |{{if $.Kinds}} {{.Why}} |{{end}} {{if ne .Status "identical"}}[view]({{.DetailLink}}){{else}}—{{end}} |
{{end}}
{{end -}}
{{if .ModifiedFiles -}}
## Modified Upstream Files

| File | Status | {{.PrevBase}} delta | {{.CurrBase}} delta |{{if $.Kinds}} What changed |{{end}} Detail |
|------|--------|------:|------:|{{if $.Kinds}}----------------|{{end}}--------|
{{range .ModifiedFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{.StatusEmoji}} | +{{.PrevAdded}} -{{.PrevRemoved}} | +{{.CurrAdded}} -{{.CurrRemoved}} |{{if $.Kinds}} {{.Why}} |{{end}} {{if ne .Status "identical"}}[view]({{.DetailLink}}){{else}}—{{end}} |
{{end}}
{{end -}}
{{if .OnlyPrevFiles -}}
## Files Only in {{.PrevBase}}

| File | Type | Delta | Notes |
|------|------|------:|-------|
{{range .OnlyPrevFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{if .IsNewETC}}NEW{{else}}MOD{{end}} | +{{.PrevAdded}} -{{.PrevRemoved}} | {{if .Why}}{{.Why}}{{else}}{{.Notes}}{{end}} |
{{end}}
{{end -}}
{{if .OnlyCurrFiles -}}
## Files Only in {{.CurrBase}}

| File | Type | Delta | Notes |
|------|------|------:|-------|
{{range .OnlyCurrFiles -}}
| ` + "`" + `{{.Path}}` + "`" + ` | {{if .IsNewETC}}NEW{{else}}MOD{{end}} | +{{.CurrAdded}} -{{.CurrRemoved}} | {{if .Why}}{{.Why}}{{else}}{{.Notes}}{{end}} |
{{end}}
{{end -}}
{{if .MovedPaths -}}
<details>
<summary>{{len .MovedPaths}} patches differ only in context or line positions</summary>
<ul>
{{range .MovedPaths}}<li><code>{{.}}</code></li>
{{end}}</ul>
</details>

{{end -}}
{{if .IdenticalPaths -}}
<details>
<summary>{{len .IdenticalPaths}} identical patches</summary>
<ul>
{{range .IdenticalPaths}}<li><code>{{.}}</code></li>
{{end}}</ul>
</details>

{{end -}}
[← Home]({{.HomeLink}})
`))

var versionCompDetailTmpl = template.Must(template.New("versioncompdetail").Parse(`# ` + "`" + `{{.Path}}` + "`" + ` — Version Comparison

| | {{.PrevBase}} | {{.CurrBase}} |
|---|---|---|
| Branch | ` + "`" + `{{.PrevBranch}}` + "`" + ` | ` + "`" + `{{.CurrBranch}}` + "`" + ` |
| Delta | +{{.PrevAdded}} -{{.PrevRemoved}} | +{{.CurrAdded}} -{{.CurrRemoved}} |
{{if .Why}}
**What changed:** {{.Why}}
{{end}}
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
  - [ECIP-1017]({{.ECIP1017Link}})
  - [ETC Forks & ECIPs]({{.ForksLink}})
  - [Migrating from core-geth]({{.CoreGethMigrationLink}})
  - [Fork Architecture]({{.ArchitectureLink}})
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
	Repo          string
	Passing       int
	Failed        int
	Skipped       int
	Total         int
	CIAvailable   bool // false when generated without --test-passed/--test-failed (e.g. workflow_dispatch)
	IsMkdocs      bool // selects mkdocs-material admonition vs plain blockquote for the failure warning
	PassingSuites []TestSuiteCount
	SkippedGroups []SkippedTestGroup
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
	CurrentLink       string // link to the real source in the fork's GitHub (with line anchor)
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
	HasCoreGeth      bool
	CoreGethFile     string
	CoreGethFileLink string
	CoreGethFunc     string
	CoreGethRef      string
	CoreGethStatus   string // "Identical", "+N -M", or "error: ..."
	CoreGethDiffText string
	// 3-way merge view
	ThreeWayHTML string
	// format-aware link + label (the subsystem this entry belongs to)
	BackLink  string
	BackLabel string
}

// ============================================================================
// Template data types — Fork Home
// ============================================================================

type ForkHomeData struct {
	Repo                 string
	Branch               string
	CommitShort          string
	CommitFull           string
	BaseTag              string
	TotalCommits         int
	TotalFiles           int
	TotalAdded           int
	TotalRemoved         int
	FuncAdded            int
	FuncRemoved          int
	ModifiedFilesAdded   int
	ModifiedFilesRemoved int
	NewFiles             int
	ModifiedFiles        int
	Commits              []CommitTableRow
	Subsystems           []SubsystemNavRow
	ExtPointsTotal       int
	HasVersionComparison bool
	PrevBase             string
	// format-aware links
	ExtPointsLink    string
	MESSLink         string
	ECIP1017Link     string
	ForksLink        string
	ArchitectureLink string
	PurgesLink       string
	CodeChangesLink  string
	CoverageLink     string
	VersionCompLink  string
	TestStatusLink   string
}

type CommitTableRow struct {
	Number  int
	Hash    string
	Subject string
	Files   int
	Added   int
	Removed int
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
	HomeLink              string
	PowMappingLink        string
	ExtPointsLink         string
	MESSLink              string
	ECIP1017Link          string
	ForksLink             string
	CoreGethMigrationLink string
	ArchitectureLink      string
	VersionCompLink       string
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
	Repo, CurrBranch, CurrBase, PrevBranch, PrevBase        string
	TotalCommon, Identical, Changed, OnlyInPrev, OnlyInCurr int
	Moved                                                   int
	IdenticalPaths, MovedPaths                              []string
	Kinds                                                   []string
	NewETCFiles                                             []VersionCompFileRow
	ModifiedFiles                                           []VersionCompFileRow
	OnlyPrevFiles                                           []VersionCompFileRow
	OnlyCurrFiles                                           []VersionCompFileRow
	// format-aware link
	HomeLink string
}

type VersionCompFileRow struct {
	Path, FileSlug, Status, StatusEmoji, Notes     string
	IsNewETC                                       bool
	PrevAdded, PrevRemoved, CurrAdded, CurrRemoved int
	Why                                            string
	// format-aware link
	DetailLink string
}

type VersionCompDetailData struct {
	Repo, Path, CurrBranch, CurrBase, PrevBranch, PrevBase string
	Why                                                    string
	Status, StatusEmoji                                    string
	IsNewETC                                               bool
	PrevAdded, PrevRemoved, CurrAdded, CurrRemoved         int
	BranchDiff                                             string // for NEW: git diff prevBranch currBranch -- file
	PrevDelta                                              string // for MOD: git diff prevBase..prevBranch -- file
	CurrDelta                                              string // for MOD: git diff currBase..currBranch -- file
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
	IsMkdocs       bool   // selects mkdocs-material admonition vs plain blockquote for callouts
	HomeLink       string // format-aware link back to the fork changelog / Home page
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

	why := make(map[string]string)
	for _, c := range prev.Changes {
		label, ok := versionChangeKinds[c.Kind]
		if !ok {
			log.Printf("WARNING: version comparison: %s: unknown change kind %q", c.Path, c.Kind)
			label = c.Kind
		}
		if why[c.Path] != "" {
			why[c.Path] += "<br>"
		}
		why[c.Path] += label + ": " + strings.TrimSpace(c.Note)
	}
	explained := make(map[string]bool)
	var identicalPaths, movedPaths []string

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
				if changedLines(prevDelta) == changedLines(currDelta) {
					status = "moved"
				} else {
					status = "changed"
					statusEmoji = "📝"
				}
				changed++
			} else {
				identical++
			}
			switch status {
			case "identical":
				identicalPaths = append(identicalPaths, path)
				continue
			case "moved":
				movedPaths = append(movedPaths, path)
				if why[path] != "" {
					log.Printf("WARNING: version comparison: change note for %s, whose patch only moved", path)
				}
				continue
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
			if status == "changed" {
				row.Why = why[path]
				explained[path] = why[path] != ""
			}

			if isNewETC {
				newETCFiles = append(newETCFiles, row)
			} else {
				modifiedFiles = append(modifiedFiles, row)
			}

			// Generate detail page for changed files
			if status == "changed" {
				detail := VersionCompDetailData{
					Repo:        repo,
					Path:        path,
					CurrBranch:  currBranch,
					CurrBase:    currBase,
					PrevBranch:  prevBranch,
					PrevBase:    prevBase,
					Status:      status,
					StatusEmoji: statusEmoji,
					IsNewETC:    isNewETC,
					PrevAdded:   ps.Added,
					PrevRemoved: ps.Removed,
					CurrAdded:   cs.Added,
					CurrRemoved: cs.Removed,
					BackLink:    lb.Depth1ToRoot("Version-Comparison"),
					Why:         why[path],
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
				Why:         why[path],
			})
			explained[path] = why[path] != ""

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
				Why:         why[path],
			})
			explained[path] = why[path] != ""
		}
	}

	for _, c := range prev.Changes {
		if _, ok := explained[c.Path]; !ok {
			log.Printf("WARNING: version comparison: change note for %s, whose patch did not change", c.Path)
		}
	}
	var kinds []string // only versions with change notes show the column
	if len(prev.Changes) > 0 {
		for _, k := range []string{"fix", "upstream", "restored", "feature", "cleanup", "test"} {
			kinds = append(kinds, versionChangeKinds[k])
		}
	}

	// Generate summary page
	compData := VersionComparisonData{
		Kinds:          kinds,
		Moved:          len(movedPaths),
		IdenticalPaths: identicalPaths,
		MovedPaths:     movedPaths,
		Repo:           repo,
		CurrBranch:     currBranch,
		CurrBase:       currBase,
		PrevBranch:     prevBranch,
		PrevBase:       prevBase,
		TotalCommon:    identical + changed,
		Identical:      identical,
		Changed:        changed,
		OnlyInPrev:     len(onlyPrevFiles),
		OnlyInCurr:     len(onlyCurrFiles),
		NewETCFiles:    newETCFiles,
		ModifiedFiles:  modifiedFiles,
		OnlyPrevFiles:  onlyPrevFiles,
		OnlyCurrFiles:  onlyCurrFiles,
		HomeLink:       lb.RootToRoot("Home"),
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
// ============================================================================
// Subsystem & Coverage pages (the unified navigation axis)
// ============================================================================

type SubsystemEntry struct {
	Name        string
	Kind        string // "symbol" | "file"
	StatusEmoji string
	PageLink    string
	Origin      string // source label: "purge_eth68", "upstream <base>", "—", …
}

type SubsystemGroup struct {
	Title   string
	Desc    string
	Entries []SubsystemEntry
}

type SubsystemPageData struct {
	Name         string
	Intro        string
	CountRevived int
	CountInPlace int
	CountNew     int
	Groups       []SubsystemGroup
	Uncovered    []CoverageRow
	HomeLink     string
	CoverageLink string
}

type CoverageRow struct {
	File    string
	Class   string // code | test | data | ci
	Covered bool
}

type CoverageSubsystem struct {
	Name    string
	Slug    string
	Total   int
	Covered int
	Rows    []CoverageRow
}

type CoveragePageData struct {
	Base         string
	Touched      int
	Documented   int
	UndocCode    int
	UndocTest    int
	UndocData    int
	UndocCI      int
	Subsystems   []CoverageSubsystem
	HomeLink     string
	ForkOnlyLink string
	// line-level provenance tallied from the symbol 3-way diffs
	ProvPurge    int
	ProvUpstream int
	ProvCommon   int
	ProvCoreGeth int
	ProvAdapted  int
	ProvFork     int
	ProvTotal    int
	ForkPct      int
}

// SubsystemNavRow is one row of the Code Changes overview / Home subsystem table.
type SubsystemNavRow struct {
	Name    string
	Link    string
	Revived int
	InPlace int
	New     int
}

var subsystemPageTmpl = template.Must(template.New("subsystem").Parse(`# {{.Name}}

{{.Intro}}

| Nature | Count |
|--------|------:|
| 🔄 Revived (from upstream pre-purge) | {{.CountRevived}} |
| ✏️ In-place (modified on upstream) | {{.CountInPlace}} |
| 🆕 New (fork-only, no upstream pedigree) | {{.CountNew}} |
{{range .Groups}}
## {{.Title}}

{{.Desc}}

| Change | Kind | Origin | Δ vs origin | |
|--------|------|--------|------------|---|
{{range .Entries -}}
| ` + "`" + `{{.Name}}` + "`" + ` | {{.Kind}} | {{.Origin}} | {{.StatusEmoji}} | [view]({{.PageLink}}) |
{{end}}
{{end -}}
{{if .Uncovered}}
## ⚠️ Touched but not yet documented

These files in this subsystem changed vs upstream but don't have a dedicated page yet
(see [Coverage]({{.CoverageLink}}) for the whole picture).

| File | Class |
|------|-------|
{{range .Uncovered -}}
| ` + "`" + `{{.File}}` + "`" + ` | {{.Class}} |
{{end}}
{{end -}}

[← Code Changes overview]({{.HomeLink}}) · [Coverage]({{.CoverageLink}})
`))

var coveragePageTmpl = template.Must(template.New("coverage").Parse(`# Coverage — fork vs upstream ` + "`" + `{{.Base}}` + "`" + `

Every file go-ethereum-classic changes versus upstream ` + "`" + `{{.Base}}` + "`" + `, and whether this
wiki documents it. This is the completeness backstop: a real ` + "`" + `git diff --name-only` + "`" + `
against upstream, grouped by subsystem, so nothing the fork touched can hide.

| Metric | Count |
|--------|------:|
| Files touched vs upstream | {{.Touched}} |
| Documented in the wiki | {{.Documented}} |
| Undocumented — production code | {{.UndocCode}} |
| Undocumented — tests | {{.UndocTest}} |
| Undocumented — fixtures/data | {{.UndocData}} |
| Undocumented — CI/build | {{.UndocCI}} |

> ` + "`" + `code` + "`" + ` gaps are the ones worth auditing; ` + "`" + `data` + "`" + ` (testdata fixtures) and ` + "`" + `ci` + "`" + `
> (workflows, build scripts) are listed for completeness but rarely need a page.

## Provenance — what's actually fork-only

Line-level origin across the symbol 3-way diffs. The fork's genuine fork-only code is the
**fork-only** lines; everything else is transplanted from upstream or adopted from core-geth.

| Origin | Lines |
|--------|------:|
| upstream pre-purge | {{.ProvPurge}} |
| upstream current | {{.ProvUpstream}} |
| common (in both) | {{.ProvCommon}} |
| core-geth | {{.ProvCoreGeth}} |
| ≈ adapted from upstream/core-geth (inferred) | {{.ProvAdapted}} |
| **fork-only** | **{{.ProvFork}}** |
| total | {{.ProvTotal}} |

**{{.ForkPct}}%** of the 3-way lines are genuinely fork-only. Exact origin matches plus the
**≈ adapted** lines (code whose origin was *inferred by similarity*, not matched exactly) make up
the rest — the adapted count is a heuristic, shown separately so it isn't mistaken for certainty.

See **[Fork-only]({{.ForkOnlyLink}})** for the symbols and files behind these lines.
{{range .Subsystems}}
## {{.Name}} — {{.Covered}}/{{.Total}} documented

| File | Class | In wiki |
|------|-------|:-------:|
{{range .Rows -}}
| ` + "`" + `{{.File}}` + "`" + ` | {{.Class}} | {{if .Covered}}✅{{else}}—{{end}} |
{{end}}
{{end -}}

[← Code Changes overview]({{.HomeLink}})
`))

// ----------------------------------------------------------------------------
// Fork-only page: the highest-scrutiny surface — code with no upstream/core-geth
// pedigree, gathered into one auditing view. Three angles on the same thing:
// fork-authored symbols, new ETC/MESS files, and the per-subsystem fork-only
// line tally from the 3-way diffs.
// ----------------------------------------------------------------------------

type ForkOnlySubsystem struct {
	Name         string
	Symbols      []SubsystemEntry
	FeatureFiles []SubsystemEntry
	TestFiles    []SubsystemEntry
	ForkLines    int
}

type ForkOnlyRow struct {
	Name         string
	Link         string
	Symbols      int
	FeatureFiles int
	TestFiles    int
	ForkLines    int
}

type ForkOnlyPageData struct {
	Base              string
	Rows              []ForkOnlyRow
	Sections          []ForkOnlySubsystem
	TotalSymbols      int
	TotalFeatureFiles int
	TotalTestFiles    int
	TotalForkLines    int
	HomeLink          string
	CoverageLink      string
}

// isForkFeatureFile reports whether a new file is a genuine ETC/MESS feature file
// (`*_etc.go`, `*_mess.go`, incl. their tests) rather than a revived `*_pow.go`
// transplant — whose body is upstream code and therefore not fork-only.
func isForkFeatureFile(p string) bool {
	return strings.Contains(p, "_etc") || strings.Contains(p, "_mess")
}

// headingAnchor replicates python-markdown's default toc slugify (the one mkdocs
// material uses) so in-page links resolve to the right `## Heading`: lowercase,
// drop everything but word chars/space/hyphen, collapse runs to a single hyphen.
// e.g. "Consensus & Ethash" → "consensus-ethash", "Total Difficulty (TD)" → "total-difficulty-td".
func headingAnchor(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == ' ' || r == '-' {
			b.WriteRune(r)
		}
	}
	parts := strings.FieldsFunc(b.String(), func(r rune) bool { return r == ' ' || r == '-' })
	return strings.Join(parts, "-")
}

var forkOnlyPageTmpl = template.Must(template.New("forkonly").Parse(`# Fork-only — code with no upstream or core-geth pedigree

The highest-scrutiny surface: everything go-ethereum-classic authored itself, with **no
pedigree** in upstream ` + "`" + `{{.Base}}` + "`" + ` or core-geth — neither transplanted from the
pre-purge nor adopted from core-geth. Three views of the same thing:

- **Symbols** — functions/types the fork added that map to no upstream or core-geth symbol.
- **ETC/MESS files** — whole files for ETC features (` + "`" + `*_etc.go` + "`" + `) and MESS (` + "`" + `*_mess.go` + "`" + `),
  with their tests counted separately. Revived ` + "`" + `*_pow.go` + "`" + ` files are *not* here —
  their bodies are transplanted upstream code.
- **Fork-only lines** — the per-subsystem tally of fork-only lines from the symbol 3-way
  diffs (the [Coverage]({{.CoverageLink}}) provenance metric, broken down by subsystem).

| Subsystem | Symbols | Feature files | Tests | Fork-only lines |
|-----------|--------:|--------------:|------:|----------------:|
{{range .Rows -}}
| {{if .Link}}[{{.Name}}]({{.Link}}){{else}}{{.Name}}{{end}} | {{.Symbols}} | {{.FeatureFiles}} | {{.TestFiles}} | {{.ForkLines}} |
{{end -}}
| **Total** | **{{.TotalSymbols}}** | **{{.TotalFeatureFiles}}** | **{{.TotalTestFiles}}** | **{{.TotalForkLines}}** |
{{range .Sections}}
## {{.Name}}
{{if .Symbols}}
**Symbols** — fork-authored, no upstream/core-geth origin:

| Symbol | | |
|--------|---|---|
{{range .Symbols -}}
| ` + "`" + `{{.Name}}` + "`" + ` | {{.StatusEmoji}} | [view]({{.PageLink}}) |
{{end}}
{{end -}}
{{if .FeatureFiles}}
**ETC/MESS feature files:**

| File | |
|------|---|
{{range .FeatureFiles -}}
| ` + "`" + `{{.Name}}` + "`" + ` | [view]({{.PageLink}}) |
{{end}}
{{end -}}
{{if .TestFiles}}
**ETC/MESS tests:**

| File | |
|------|---|
{{range .TestFiles -}}
| ` + "`" + `{{.Name}}` + "`" + ` | [view]({{.PageLink}}) |
{{end}}
{{end -}}
{{if .ForkLines}}
*{{.ForkLines}} fork-only lines in this subsystem's 3-way diffs.*
{{end}}
{{end}}
[← Code Changes overview]({{.HomeLink}}) · [Coverage]({{.CoverageLink}})
`))

func generateMkdocsYml(outDir string, subsystemNav []SidebarCategory, hasVersionComparison bool, repoSlug string) {
	var nav strings.Builder
	nav.WriteString("nav:\n")
	nav.WriteString("  - Home: index.md\n")
	nav.WriteString("  - Understanding the Fork:\n")
	nav.WriteString("    - Fork Architecture: fork-architecture.md\n")
	nav.WriteString("    - Upstream Purges & Sources: upstream-purges.md\n")
	nav.WriteString("  - Code Changes:\n")
	nav.WriteString("    - Overview: code-changes.md\n")
	for _, s := range subsystemNav {
		// s.Link is already mkdocs-format: "subsystem-consensus-ethash.md"
		nav.WriteString(fmt.Sprintf("    - %s: %s\n", s.Name, s.Link))
	}
	nav.WriteString("    - Coverage: coverage.md\n")
	nav.WriteString("    - Fork-only: fork-only.md\n")
	nav.WriteString("    - Extension Points: extension-points.md\n")
	if hasVersionComparison {
		nav.WriteString("    - Version Comparison: version-comparison.md\n")
	}
	nav.WriteString("  - ETC Features:\n")
	nav.WriteString("    - ECIP-1017 Monetary Policy: ecip-1017-monetary-policy.md\n")
	nav.WriteString("    - MESS Artificial Finality: mess-artificial-finality.md\n")
	nav.WriteString("    - Network Forks & ECIPs: etc-forks.md\n")
	nav.WriteString("    - Migrating from core-geth: migrating-from-core-geth.md\n")
	nav.WriteString("  - Quality:\n")
	nav.WriteString("    - Test Status: test-status.md\n")

	// diffs/**, file-diffs/**, and the version-comparison/ detail pages are generated
	// but deliberately not linked from nav (the subsystem pages / Version Comparison
	// overview are the entry points); not_in_nav silences mkdocs's orphan-page warning
	// for them instead of forcing them into a nav that doesn't need them individually.
	notInNav := "not_in_nav: |\n  diffs/**\n  file-diffs/**\n  version-comparison/*\n"

	yml := fmt.Sprintf(`site_name: Go Ethereum Classic — Fork Documentation
repo_url: https://github.com/%s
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
%s%s`, repoSlug, notInNav, nav.String())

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

/* 3-way single-column view: getc code, each line coloured by origin
   (pre-purge / upstream / common / fork-only); ↗ links to the origin line. */
.tw-code { font-family: var(--md-code-font, monospace); font-size: 12px; line-height: 1.5; overflow-x: auto; border: 1px solid #00000022; border-radius: 4px; margin: 0.3em 0 0.8em; }
.tw-inner { min-width: 100%; width: fit-content; }
.tw-inner > div { white-space: pre; padding: 0 12px 0 26px; position: relative; }
.tw-inner > div.purge { background: rgba(82,196,26,0.16); }
.tw-inner > div.upstream { background: rgba(24,144,255,0.16); }
.tw-inner > div.fork { background: rgba(250,219,20,0.26); }
.tw-inner > div.coregeth { background: rgba(146,84,222,0.16); }
.tw-inner > div.adapted { box-shadow: inset 3px 0 0 rgba(120,120,120,0.6); }
.tw-inner .approx { color: #888; opacity: 0.85; font-weight: bold; }
.tw-inner .mk { position: absolute; left: 2px; width: 22px; text-align: center; user-select: none; }
.tw-inner .src { text-decoration: none; opacity: 0.45; }
.tw-inner .src:hover { opacity: 1; }
.tw-legend { font-size: 11.5px; margin: 0.4em 0 0.3em; }
.tw-legend span { padding: 1px 7px; border-radius: 3px; margin-right: 6px; }
.tw-legend .l-purge { background: rgba(82,196,26,0.35); }
.tw-legend .l-up { background: rgba(24,144,255,0.35); }
.tw-legend .l-fork { background: rgba(250,219,20,0.45); }
.tw-legend .l-cg { background: rgba(146,84,222,0.30); }
.tw-legend .l-adapted { background: rgba(120,120,120,0.15); box-shadow: inset 3px 0 0 rgba(120,120,120,0.7); }
.tw-legend .l-com { background: rgba(0,0,0,0.06); }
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
	js := fmt.Sprintf(`(function() {
  var repo = "https://github.com/%s/releases/tag/";
  setInterval(function() {
    var m = location.pathname.match(/\/(\d+\.\d+\.\d+)\//);
    if (m) {
      var tagURL = repo + "v" + m[1] + "-etc.1";
      document.querySelectorAll("a.md-source").forEach(function(link) {
        if (link.href !== tagURL) link.href = tagURL;
      });
    }
    // Open external links (other hosts, e.g. GitHub) in a new tab.
    document.querySelectorAll("a[href]").forEach(function(a) {
      if (a.hostname && a.hostname !== location.hostname && !a.target) {
        a.target = "_blank";
        a.rel = "noopener";
      }
    });
  }, 500);
})();
`, repoSlug)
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
func generateWikiIndex(outDir, repoSlug string) {
	owner, repo := splitOwnerRepo(repoSlug)
	pagesURL := fmt.Sprintf("https://%s.github.io/%s/", owner, repo)
	content := fmt.Sprintf(`# Go Ethereum Classic — Documentation

Full documentation available at: %s

- [Latest](%s)
`, pagesURL, pagesURL)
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
	testFailed := flag.Int("test-failed", 0, "Number of failing tests from CI (0 = none/not available)")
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

	checkForkDependencies(absRepoRoot, changelog)
	checkUnusedRevivals(absRepoRoot, mapping)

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
	// --- Subsystem axis accumulation (the unified navigation) ---
	// Every pow-mapping symbol and fork-changelog file is filed under a canonical
	// subsystem, split by nature (revived / in-place / new). These feed the
	// per-subsystem pages and the Code Changes overview.
	provenance := map[string]int{}           // line-level origin tally from the 3-way diffs
	provBySub := map[string]map[string]int{} // same tally, keyed by subsystem (for the Fork-only page)
	subRevived := map[string][]SubsystemEntry{}
	subInPlace := map[string][]SubsystemEntry{}
	subNew := map[string][]SubsystemEntry{}
	addSub := func(name, nature string, e SubsystemEntry) {
		switch nature {
		case "revived":
			subRevived[name] = append(subRevived[name], e)
		case "in-place":
			subInPlace[name] = append(subInPlace[name], e)
		default:
			subNew[name] = append(subNew[name], e)
		}
	}
	forkChangelogFiles := map[string]bool{}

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

			// Originality check: an entry marked new (no origin) whose symbol is actually
			// defined in a pre-purge source or in core-geth is likely mis-classified
			// (missing an `original`). Surface it so a false "fork-only" can't slip through.
			if isNewETC && entry.Kind != DeclFile && entry.Current.Func != "" {
				pat := symbolDefPattern(entry.Kind, entry.Current.Func, entry.Current.Receiver)
				var found []string
				for srcName, ref := range mapping.Sources {
					if strings.HasSuffix(ref, "~1") && symbolDefinedInRef(absRepoRoot, ref, pat) {
						found = append(found, srcName)
					}
				}
				if mapping.CoreGeth != nil && absCoreGethRoot != "" && symbolDefinedInRef(absCoreGethRoot, mapping.CoreGeth.Ref, pat) {
					found = append(found, "core-geth")
				}
				if len(found) > 0 {
					sort.Strings(found)
					log.Printf("WARN [%s]: marked new (no origin) but its symbol is defined in %v — possible mis-classification (missing `original`?)", entry.Name, found)
				}
			}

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

			// Link to the real source in the fork's GitHub, anchored to the symbol's lines.
			// This is the only "go to source" for NEW-ETC symbols (no upstream original).
			currLink := fmt.Sprintf("https://github.com/%s/blob/%s/%s", mapping.Repo, mapping.Branch, entry.Current.File)
			if cs, ce, ok := declLineRange(currFileData, entry.Kind, entry.Current.Func, entry.Current.Receiver); ok {
				if ce > cs {
					currLink += fmt.Sprintf("#L%d-L%d", cs, ce)
				} else {
					currLink += fmt.Sprintf("#L%d", cs)
				}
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
				if entry.Kind == DeclFile {
					origFuncDisplay = "(entire file)"
				} else if entry.Original.Lines != "" {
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
					sourceLabel = "upstream " + changelog.BaseCommit
					origContext = "vs upstream " + changelog.BaseCommit + " (modified in-place)"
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
			if entry.Kind == DeclFile {
				currFuncDisplay = "(entire file)"
			} else if entry.Current.Receiver != "" {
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
			if entry.CoreGeth != nil && mapping.CoreGeth != nil && (entry.Original == nil || entry.Original.Source != "core_geth") && absCoreGethRoot != "" {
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
					coreGethStatus = "fetch error"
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
						coreGethStatus = "extract error"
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

			// 3-way: single-column origin view of revived symbols — each getc line is
			// coloured by where it came from (pre-purge / upstream / fork-only). When
			// upstream removed the symbol there is no upstream column (green/yellow only).
			// Skip the 3-way for line-range fragments (entry uses `lines:`): those are
			// inline snippets, not whole symbols, so they don't align as three versions.
			var threeWayHTML string
			if !isNewETC && entry.Original != nil && entry.Original.Lines == "" && entry.Current.Lines == "" && strings.HasPrefix(entry.Original.Source, "purge") {
				const ghBase = "https://github.com/ethereum/go-ethereum/blob"
				upstreamRef := changelog.BaseCommit
				uLines, uStart, uURL := []string{}, 0, ""
				if upData, uerr := gitShow(absRepoRoot, upstreamRef, entry.Original.File); uerr == nil {
					if uSrc, eerr := extractDecl(upData, entry.Kind, entry.Original.Func, entry.Original.Receiver); eerr == nil {
						uLines = strings.Split(uSrc, "\n")
						if s, _, ok := declLineRange(upData, entry.Kind, entry.Original.Func, entry.Original.Receiver); ok {
							uStart = s
							uURL = fmt.Sprintf("%s/%s/%s", ghBase, upstreamRef, entry.Original.File)
						}
					}
				}
				pStart, pURL := 0, ""
				if od, e := fetchSourceFile(absRepoRoot, absCoreGethRoot, mapping.Sources, mapping.CoreGeth, entry.Original.Source, entry.Original.File); e == nil {
					if s, _, ok := declLineRange(od, entry.Kind, entry.Original.Func, entry.Original.Receiver); ok {
						pStart = s
						pURL = fmt.Sprintf("%s/%s/%s", ghBase, resolvedSources[entry.Original.Source], entry.Original.File)
					}
				}
				// core-geth as a fourth origin: getc lines absent from upstream but present
				// in core-geth are adopted from core-geth, not invented by the fork.
				cgLines, cgStart, cgURL := []string{}, 0, ""
				if entry.CoreGeth != nil && entry.CoreGeth.Lines == "" && mapping.CoreGeth != nil && absCoreGethRoot != "" {
					cgFile := entry.CoreGeth.File
					if cgFile == "" {
						cgFile = entry.Current.File
					}
					cgFunc := entry.CoreGeth.Func
					if cgFunc == "" {
						cgFunc = entry.Current.Func
					}
					cgRecv := entry.CoreGeth.Receiver
					if cgRecv == "" {
						cgRecv = entry.Current.Receiver
					}
					if cgData, e := gitShow(absCoreGethRoot, mapping.CoreGeth.Ref, cgFile); e == nil {
						if cgSrc, e2 := extractDecl(cgData, entry.Kind, cgFunc, cgRecv); e2 == nil {
							cgLines = strings.Split(cgSrc, "\n")
							if s, _, ok := declLineRange(cgData, entry.Kind, cgFunc, cgRecv); ok {
								cgStart = s
								cgURL = fmt.Sprintf("https://github.com/%s/%s/blob/%s/%s", mapping.CoreGeth.org, mapping.CoreGeth.repo, mapping.CoreGeth.Ref, cgFile)
							}
						}
					}
				}
				rows := threeWayAlign(strings.Split(origSource, "\n"), strings.Split(currSource, "\n"), uLines, cgLines, pStart, uStart, cgStart)
				esub := entrySubsystem(entry)
				if provBySub[esub] == nil {
					provBySub[esub] = map[string]int{}
				}
				for _, r := range rows {
					cls := r.Class
					if r.Adapted {
						cls = "adapted"
					}
					provenance[cls]++
					provBySub[esub][cls]++
				}
				threeWayHTML = renderThreeWay(rows, pURL, uURL, cgURL)
			}

			// Write diff page
			pageData := DiffPageData{
				Name:              entry.Name,
				OrigFileDisplay:   origFileDisplay,
				CurrentFile:       filepath.Base(entry.Current.File),
				CurrentLink:       currLink,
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
				ThreeWayHTML:      threeWayHTML,
				BackLink:          lb.Depth2ToRoot(subsystemSlug(entrySubsystem(entry))),
				BackLabel:         entrySubsystem(entry),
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

			// Subsystem axis: file every symbol under its subsystem, by nature.
			powSubsys := entrySubsystem(entry)
			powNature, powOrigin := "new", "—"
			if !isNewETC {
				if entry.Original.Source == "upstream" {
					powNature, powOrigin = "in-place", "upstream "+changelog.BaseCommit
				} else {
					powNature, powOrigin = "revived", entry.Original.Source // purge* or core_geth
				}
			}
			powKind := "symbol"
			if entry.Kind == DeclFile {
				powKind = "file"
			}
			addSub(powSubsys, powNature, SubsystemEntry{
				Name:        entry.Name,
				Kind:        powKind,
				StatusEmoji: statusEmoji,
				PageLink:    pageLink,
				Origin:      powOrigin,
			})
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
			{DeclFile, "Files"},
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

		for _, file := range cat.Files {
			stat := allNumstat[file.Path]

			// Determine file type
			existsInBase := gitFileExists(absRepoRoot, changelog.BaseCommit, file.Path)
			existsInHead := gitFileExists(absRepoRoot, "HEAD", file.Path)

			fileType := "MOD"
			if !existsInBase && existsInHead {
				fileType = "NEW"
			} else if existsInBase && !existsInHead {
				fileType = "DEL"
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
				Category:             subsystemFor(file.Path),
				CategoryLink:         lb.Depth2ToRoot(subsystemSlug(subsystemFor(file.Path))),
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

			// Subsystem axis: file every changed file under its subsystem.
			forkChangelogFiles[file.Path] = true
			fSubsys := subsystemFor(file.Path)
			fNature, fOrigin := "in-place", "upstream "+changelog.BaseCommit
			fStatus := fmt.Sprintf("**+%d -%d**", stat.Added, stat.Removed)
			if fileType == "NEW" {
				fNature, fOrigin, fStatus = "new", "—", "🆕"
			}
			addSub(fSubsys, fNature, SubsystemEntry{
				Name:        file.Path,
				Kind:        "file",
				StatusEmoji: fStatus,
				PageLink:    lb.RootToFileDiff(catSlug, fSlug),
				Origin:      fOrigin,
			})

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

		// Per-category File-Diffs index pages are legacy wiki-only; mkdocs navigates
		// these files through their subsystem page instead.
		if !lb.IsMkdocs() {
			catPageFile := filepath.Join(outputRoot, lb.PageFilename("File-Diffs-"+catSlug))
			f, err := os.Create(catPageFile)
			if err != nil {
				log.Fatalf("Failed to create category page %s: %v", catPageFile, err)
			}
			if err := categoryPageTmpl.Execute(f, catData); err != nil {
				log.Fatalf("Failed to execute category template for %s: %v", cat.Name, err)
			}
			f.Close()
		}

		// Skip MESS from the sidebar — it has its own unified page
		if cat.Name != "MESS Artificial Finality" {
			sidebarFileCategories = append(sidebarFileCategories, SidebarCategory{
				Name: cat.Name,
				Link: lb.RootToRoot("File-Diffs-" + catSlug),
			})
		}
	}

	// ================================================================
	// Generate subsystem pages + Code Changes overview + Coverage
	// (the unified navigation axis: subsystem first, nature as attribute)
	// ================================================================
	var subsystemNav []SidebarCategory
	var subsystemSummary []SubsystemNavRow
	{
		covered := func(p string) bool { return powMappingFiles[p] || forkChangelogFiles[p] }
		sortEntries := func(es []SubsystemEntry) {
			sort.Slice(es, func(i, j int) bool { return es[i].Name < es[j].Name })
		}

		// Group every file the fork touches vs upstream (allNumstat keys) by subsystem.
		touchedBySub := map[string][]string{}
		for p := range allNumstat {
			s := subsystemFor(p)
			if s == "" {
				s = "Build & Meta" // defensive: table validated to leave none unclassified
				log.Printf("WARN: touched file %q has no subsystem; filed under Build & Meta", p)
			}
			touchedBySub[s] = append(touchedBySub[s], p)
		}

		intros := map[string]string{
			"Consensus & Ethash":    "The PoW engine: the ethash algorithm, sealer and verifier, plus the ETC consensus wrapper that applies ECIP-1017 era rewards.",
			"Total Difficulty (TD)": "The total-difficulty machinery upstream removed when it nuked TD (#30809): rawdb accessors, the freezer column, headerchain/blockchain TD tracking, and PoW fork choice.",
			"Core & EVM":            "Block processing, state transition, and the EVM — including the ETC opcode tables and the IsEIP1559/Mystique base-fee handling.",
			"Sync & Downloader":     "Block synchronization: the legacy (pre-merge) downloader, the concurrent header fetcher, and the block-announcement fetcher.",
			"eth Protocol":          "The eth/68 wire protocol: message types, handshake with TD exchange, peer handling, and the devp2p test suite.",
			"Eth Service":           "The eth.Ethereum service wiring: backend assembly, the protocol handler, peer lifecycle, and node plumbing.",
			"Miner":                 "Block production: the PoW worker, uncle handling, and the mining lifecycle.",
			"MESS":                  "Modified Exponential Subjective Scoring (ECBP-1100) — ETC's artificial-finality reorg filter and its sync-time activation.",
			"RPC & API":             "JSON-RPC and API surfaces: the ethapi backend, mining RPCs, gas price, graphql, and ethstats reporting.",
			"CLI, Config & Genesis": "Command-line flags, chain configuration, bootnodes, the ETC/Mordor genesis, and the core-geth datadir migration.",
			"Build & Meta":          "Build, dependencies, CI workflows, and version metadata.",
		}

		coverageLink := lb.RootToRoot("Coverage")
		overviewLink := lb.RootToRoot("Code-Changes")
		forkOnlyLink := lb.RootToRoot("Fork-only")

		var covSubsystems []CoverageSubsystem
		var ovBuf strings.Builder
		ovBuf.WriteString("# Code Changes\n\nNavigate the fork's changes by **subsystem**. Every entry is tagged by nature — " +
			"🔄 revived (transplanted from upstream pre-purge), ✏️ in-place (modified on upstream), " +
			"🆕 new (fork-only, no upstream pedigree). See [Coverage](" + coverageLink + ") for completeness vs upstream.\n\n" +
			"| Subsystem | 🔄 | ✏️ | 🆕 |\n|-----------|---:|---:|---:|\n")

		for _, name := range canonicalSubsystems {
			rev := subRevived[name]
			inp := subInPlace[name]
			nw := subNew[name]
			sortEntries(rev)
			sortEntries(inp)
			sortEntries(nw)

			// Coverage for this subsystem (over every touched file).
			var covRows []CoverageRow
			var uncoveredCode []CoverageRow
			tcovered := 0
			files := touchedBySub[name]
			sort.Strings(files)
			for _, p := range files {
				c := covered(p)
				if c {
					tcovered++
				}
				cr := CoverageRow{File: p, Class: fileClass(p), Covered: c}
				covRows = append(covRows, cr)
				if !c && fileClass(p) == "code" {
					uncoveredCode = append(uncoveredCode, cr)
				}
			}
			if len(files) > 0 {
				covSubsystems = append(covSubsystems, CoverageSubsystem{
					Name: name, Slug: subsystemSlug(name), Total: len(files), Covered: tcovered, Rows: covRows,
				})
			}

			// Skip subsystems with no documented entries (overview/nav).
			if len(rev)+len(inp)+len(nw) == 0 {
				continue
			}

			var groups []SubsystemGroup
			if len(rev) > 0 {
				groups = append(groups, SubsystemGroup{Title: "🔄 Revived (from upstream pre-purge)", Desc: "Code upstream deleted, transplanted back from the commit just before its removal.", Entries: rev})
			}
			if len(inp) > 0 {
				groups = append(groups, SubsystemGroup{Title: "✏️ In-place (modified on upstream)", Desc: "Upstream files the fork edits in place; the diff is against upstream `" + changelog.BaseCommit + "`.", Entries: inp})
			}
			if len(nw) > 0 {
				groups = append(groups, SubsystemGroup{Title: "🆕 New (fork-only)", Desc: "Files with no upstream pedigree — the highest-scrutiny changes.", Entries: nw})
			}

			fn := subsystemSlug(name)
			pd := SubsystemPageData{
				Name:         name,
				Intro:        intros[name],
				CountRevived: len(rev),
				CountInPlace: len(inp),
				CountNew:     len(nw),
				Groups:       groups,
				Uncovered:    uncoveredCode,
				HomeLink:     overviewLink,
				CoverageLink: coverageLink,
			}
			pf, err := os.Create(filepath.Join(outputRoot, lb.PageFilename(fn)))
			if err != nil {
				log.Fatalf("Failed to create %s: %v", fn, err)
			}
			if err := subsystemPageTmpl.Execute(pf, pd); err != nil {
				log.Fatalf("Failed to execute subsystem template for %s: %v", name, err)
			}
			pf.Close()

			link := lb.RootToRoot(fn)
			subsystemNav = append(subsystemNav, SidebarCategory{Name: name, Link: link})
			subsystemSummary = append(subsystemSummary, SubsystemNavRow{Name: name, Link: link, Revived: len(rev), InPlace: len(inp), New: len(nw)})
			ovBuf.WriteString(fmt.Sprintf("| [%s](%s) | %d | %d | %d |\n", name, link, len(rev), len(inp), len(nw)))
		}

		// Write Code Changes overview page.
		ovBuf.WriteString("\n[Coverage — fork vs upstream](" + coverageLink + ") · " +
			"[Fork-only — no upstream/core-geth pedigree](" + forkOnlyLink + ")\n")
		if err := os.WriteFile(filepath.Join(outputRoot, lb.PageFilename("Code-Changes")), []byte(ovBuf.String()), 0644); err != nil {
			log.Fatalf("Failed to write Code-Changes.md: %v", err)
		}

		// Write Coverage page.
		totDoc, undoc := 0, map[string]int{}
		touchedTotal := 0
		for p := range allNumstat {
			touchedTotal++
			if covered(p) {
				totDoc++
			} else {
				undoc[fileClass(p)]++
			}
		}
		provTotal := provenance["purge"] + provenance["upstream"] + provenance["common"] + provenance["coregeth"] + provenance["adapted"] + provenance["fork"]
		forkPct := 0
		if provTotal > 0 {
			forkPct = provenance["fork"] * 100 / provTotal
		}
		covData := CoveragePageData{
			Base:         changelog.BaseCommit,
			Touched:      touchedTotal,
			Documented:   totDoc,
			UndocCode:    undoc["code"],
			UndocTest:    undoc["test"],
			UndocData:    undoc["data"],
			UndocCI:      undoc["ci"],
			Subsystems:   covSubsystems,
			HomeLink:     overviewLink,
			ForkOnlyLink: forkOnlyLink,
			ProvPurge:    provenance["purge"],
			ProvUpstream: provenance["upstream"],
			ProvCommon:   provenance["common"],
			ProvCoreGeth: provenance["coregeth"],
			ProvAdapted:  provenance["adapted"],
			ProvFork:     provenance["fork"],
			ProvTotal:    provTotal,
			ForkPct:      forkPct,
		}
		cf, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Coverage")))
		if err != nil {
			log.Fatalf("Failed to create Coverage.md: %v", err)
		}
		if err := coveragePageTmpl.Execute(cf, covData); err != nil {
			log.Fatalf("Failed to execute coverage template: %v", err)
		}
		cf.Close()
		log.Printf("Subsystem pages: %d; Coverage: %d touched, %d documented, %d undoc-code",
			len(subsystemNav), touchedTotal, totDoc, undoc["code"])

		// Write Fork-only page: the highest-scrutiny surface (no upstream/core-geth
		// pedigree), gathered from the new symbols, the ETC/MESS feature files, and
		// the per-subsystem fork-only line tally.
		var foRows []ForkOnlyRow
		var foSections []ForkOnlySubsystem
		totSym, totFeat, totTest, totLines := 0, 0, 0, 0
		for _, name := range canonicalSubsystems {
			var syms, featFiles, testFiles []SubsystemEntry
			for _, e := range subNew[name] {
				switch {
				case e.Kind == "symbol":
					syms = append(syms, e)
				case e.Kind == "file" && isForkFeatureFile(e.Name):
					if fileClass(e.Name) == "test" {
						testFiles = append(testFiles, e)
					} else {
						featFiles = append(featFiles, e)
					}
				}
			}
			sortEntries(syms)
			sortEntries(featFiles)
			sortEntries(testFiles)
			lines := provBySub[name]["fork"]
			nFiles := len(featFiles) + len(testFiles)
			if len(syms)+nFiles == 0 && lines == 0 {
				continue
			}
			// In-page anchor to this subsystem's section below — but only when there
			// IS a section (symbols or files). Lines-only rows have nothing to jump to.
			link := ""
			if len(syms)+nFiles > 0 {
				link = "#" + headingAnchor(name)
			}
			foRows = append(foRows, ForkOnlyRow{
				Name: name, Link: link,
				Symbols: len(syms), FeatureFiles: len(featFiles), TestFiles: len(testFiles), ForkLines: lines,
			})
			totSym += len(syms)
			totFeat += len(featFiles)
			totTest += len(testFiles)
			totLines += lines
			if len(syms)+nFiles > 0 {
				foSections = append(foSections, ForkOnlySubsystem{
					Name: name, Symbols: syms, FeatureFiles: featFiles, TestFiles: testFiles, ForkLines: lines,
				})
			}
		}
		foData := ForkOnlyPageData{
			Base:              changelog.BaseCommit,
			Rows:              foRows,
			Sections:          foSections,
			TotalSymbols:      totSym,
			TotalFeatureFiles: totFeat,
			TotalTestFiles:    totTest,
			TotalForkLines:    totLines,
			HomeLink:          overviewLink,
			CoverageLink:      coverageLink,
		}
		ff, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Fork-only")))
		if err != nil {
			log.Fatalf("Failed to create Fork-only.md: %v", err)
		}
		if err := forkOnlyPageTmpl.Execute(ff, foData); err != nil {
			log.Fatalf("Failed to execute fork-only template: %v", err)
		}
		ff.Close()
		log.Printf("Fork-only page: %d symbols, %d feature files, %d tests, %d fork-only lines",
			totSym, totFeat, totTest, totLines)
	}

	// ================================================================
	// Process extension-points.yaml (generates Extension-Points.md)
	// ================================================================

	var extPointsTotal int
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
				validateExtPointAnchor(absRepoRoot, pt)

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
	// Generate ECIP-1017 feature page (era-based monetary policy)
	// ================================================================

	{
		ecip1017Defs := []struct {
			path string
			desc string
		}{
			{"consensus/etc/engine.go", "ETC consensus engine — accumulateRewardsETC, getBlockEra, getBlockWinnerRewardByEra"},
			{"params/protocol_params_etc.go", "ECIP-1017 disinflation constants (reward × 4/5 per era)"},
			{"consensus/etc/rewards_test.go", "Era-based reward schedule tests"},
		}
		var ecip1017Files []FeatureDedicatedFile
		for _, d := range ecip1017Defs {
			stat := allNumstat[d.path]
			diffLink := ""
			if link, ok := fileDiffPages[d.path]; ok {
				diffLink = link
			}
			ecip1017Files = append(ecip1017Files, FeatureDedicatedFile{
				File:        d.path,
				FileLink:    fmt.Sprintf("https://github.com/%s/blob/%s/%s", mapping.Repo, mapping.Branch, d.path),
				Description: d.desc,
				Added:       stat.Added,
				Removed:     stat.Removed,
				DiffLink:    diffLink,
			})
		}
		ecip1017Data := FeaturePageData{
			FeatureName:    "ECIP-1017",
			Slug:           "ECIP-1017-Monetary-Policy",
			Repo:           mapping.Repo,
			Branch:         mapping.Branch,
			Description:    "Era-based monetary policy",
			DedicatedFiles: len(ecip1017Files),
			DedicatedList:  ecip1017Files,
		}
		ecipFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("ECIP-1017-Monetary-Policy")))
		if err != nil {
			log.Fatalf("Failed to create ECIP-1017-Monetary-Policy.md: %v", err)
		}
		if err := ecip1017PageTmpl.Execute(ecipFile, ecip1017Data); err != nil {
			log.Fatalf("Failed to execute ECIP-1017 template: %v", err)
		}
		ecipFile.Close()
		log.Printf("ECIP-1017-Monetary-Policy.md generated: %d dedicated files", len(ecip1017Files))
	}

	// ================================================================
	// Generate ETC Network Forks reference page
	// ================================================================

	// Cross-check the hardcoded fork-activation values in etcForksPageTmpl and
	// messPageTmpl (rendered above) against params/config_etc.go.
	checkForkTablesAgainstConfig(absRepoRoot)

	{
		forksDefs := []struct {
			path string
			desc string
		}{
			{"params/config_etc.go", "ClassicChainConfig and MordorChainConfig — all ETC fork blocks and ECIP activations"},
			{"params/config.go", "ETC chain config fields (ECIP fork blocks, Spiral)"},
			{"params/bootnodes_etc.go", "ETC and Mordor bootstrap nodes"},
		}
		var forksFiles []FeatureDedicatedFile
		for _, d := range forksDefs {
			stat := allNumstat[d.path]
			diffLink := ""
			if link, ok := fileDiffPages[d.path]; ok {
				diffLink = link
			}
			forksFiles = append(forksFiles, FeatureDedicatedFile{
				File:        d.path,
				FileLink:    fmt.Sprintf("https://github.com/%s/blob/%s/%s", mapping.Repo, mapping.Branch, d.path),
				Description: d.desc,
				Added:       stat.Added,
				Removed:     stat.Removed,
				DiffLink:    diffLink,
			})
		}
		forksData := FeaturePageData{DedicatedList: forksFiles}
		forksFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("ETC-Forks")))
		if err != nil {
			log.Fatalf("Failed to create ETC-Forks.md: %v", err)
		}
		if err := etcForksPageTmpl.Execute(forksFile, forksData); err != nil {
			log.Fatalf("Failed to execute ETC Forks template: %v", err)
		}
		forksFile.Close()
		log.Printf("ETC-Forks.md generated: %d dedicated files", len(forksFiles))
	}

	// ================================================================
	// Generate "Migrating from core-geth" feature page
	// ================================================================

	{
		coregethMigrationDefs := []struct {
			path string
			desc string
		}{
			{"core/coregeth_migration.go", "One-shot on-disk migration — rewrites a core-geth chain config into this client's canonical format on first startup"},
		}
		var coregethMigrationFiles []FeatureDedicatedFile
		for _, d := range coregethMigrationDefs {
			stat := allNumstat[d.path]
			diffLink := ""
			if link, ok := fileDiffPages[d.path]; ok {
				diffLink = link
			}
			coregethMigrationFiles = append(coregethMigrationFiles, FeatureDedicatedFile{
				File:        d.path,
				FileLink:    fmt.Sprintf("https://github.com/%s/blob/%s/%s", mapping.Repo, mapping.Branch, d.path),
				Description: d.desc,
				Added:       stat.Added,
				Removed:     stat.Removed,
				DiffLink:    diffLink,
			})
		}
		coregethMigrationData := FeaturePageData{
			FeatureName:    "Migrating from core-geth",
			Slug:           "Migrating-From-Core-Geth",
			Repo:           mapping.Repo,
			Branch:         mapping.Branch,
			Description:    "Adopting a core-geth datadir with no resync",
			DedicatedFiles: len(coregethMigrationFiles),
			DedicatedList:  coregethMigrationFiles,
			IsMkdocs:       lb.IsMkdocs(),
			HomeLink:       lb.RootToRoot("Home"),
		}
		coregethMigrationFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Migrating-From-Core-Geth")))
		if err != nil {
			log.Fatalf("Failed to create Migrating-From-Core-Geth.md: %v", err)
		}
		if err := coregethMigrationPageTmpl.Execute(coregethMigrationFile, coregethMigrationData); err != nil {
			log.Fatalf("Failed to execute Migrating-From-Core-Geth template: %v", err)
		}
		coregethMigrationFile.Close()
		log.Printf("Migrating-From-Core-Geth.md generated: %d dedicated files", len(coregethMigrationFiles))
	}

	// ================================================================
	// Generate Fork Architecture page
	// ================================================================

	{
		archFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Fork-Architecture")))
		if err != nil {
			log.Fatalf("Failed to create Fork-Architecture.md: %v", err)
		}
		if err := forkArchPageTmpl.Execute(archFile, ForkArchData{Branch: mapping.Branch, BaseTag: changelog.BaseCommit}); err != nil {
			log.Fatalf("Failed to execute Fork Architecture template: %v", err)
		}
		archFile.Close()
		log.Printf("Fork-Architecture.md generated")
	}

	// ================================================================
	// Generate Upstream Purges & Sources page
	// ================================================================

	{
		removalByCommit := map[string]Removal{}
		for _, r := range mapping.Removals {
			removalByCommit[r.Commit] = r
		}
		var purges, otherBases []PurgeRow
		var upstreamRef string
		for name, ref := range mapping.Sources {
			if strings.HasSuffix(ref, "~1") {
				if r, ok := removalByCommit[strings.TrimSuffix(ref, "~1")]; ok {
					purges = append(purges, PurgeRow{Name: name, Ref: ref, PR: r.PR, Title: r.Title})
					continue
				}
			}
			if name == "upstream" {
				upstreamRef = ref
				continue
			}
			// Any other non-purge source is unexpected: every source should be either a
			// pre-purge commit (correlated with a removal PR) or the `upstream` base
			// release. Surface it rather than dropping it silently — this is how a stale
			// "base reference" (like the old eth68_base) would show up for correction.
			otherBases = append(otherBases, PurgeRow{Name: name, Ref: ref, Desc: "Non-purge source — check whether it should be correlated with a removal PR."})
			log.Printf("WARN: source %q=%q is neither a removal-correlated purge nor `upstream`", name, ref)
		}
		sort.Slice(purges, func(i, j int) bool { return purges[i].Name < purges[j].Name })
		sort.Slice(otherBases, func(i, j int) bool { return otherBases[i].Name < otherBases[j].Name })
		purgesFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("Upstream-Purges")))
		if err != nil {
			log.Fatalf("Failed to create Upstream-Purges.md: %v", err)
		}
		if err := purgesPageTmpl.Execute(purgesFile, PurgesPageData{Purges: purges, UpstreamRef: upstreamRef, OtherBases: otherBases}); err != nil {
			log.Fatalf("Failed to execute Upstream Purges template: %v", err)
		}
		purgesFile.Close()
		log.Printf("Upstream-Purges.md generated: %d purges, upstream=%s, %d other", len(purges), upstreamRef, len(otherBases))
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
	funcAdded, funcRemoved := 0, 0 // functional code only: excludes data fixtures (testdata) and CI/build
	newFileCount, modifiedFileCount := 0, 0
	for path, stat := range allNumstat {
		totalAdded += stat.Added
		totalRemoved += stat.Removed
		// Functional code = Go production + test only. fileClass lumps README.md / go.mod /
		// go.sum into "code", so additionally require a .go suffix to keep this Go-only.
		if c := fileClass(path); strings.HasSuffix(path, ".go") && (c == "code" || c == "test") {
			funcAdded += stat.Added
			funcRemoved += stat.Removed
		}
		if gitFileExists(absRepoRoot, changelog.BaseCommit, path) {
			modifiedAdded += stat.Added
			modifiedRemoved += stat.Removed
			modifiedFileCount++
		} else {
			newFileCount++
		}
	}

	// Get repo version info
	commitShort := gitCommitShort(absRepoRoot)
	commitFull := gitCommitFull(absRepoRoot)

	// ================================================================
	// Generate Home.md (fork overview)
	// ================================================================

	forkHomeData := ForkHomeData{
		Repo:                 mapping.Repo,
		Branch:               mapping.Branch,
		CommitShort:          commitShort,
		CommitFull:           commitFull,
		BaseTag:              changelog.BaseCommit,
		TotalCommits:         len(commitStats),
		TotalFiles:           totalFiles,
		TotalAdded:           totalAdded,
		TotalRemoved:         totalRemoved,
		FuncAdded:            funcAdded,
		FuncRemoved:          funcRemoved,
		ModifiedFilesAdded:   modifiedAdded,
		ModifiedFilesRemoved: modifiedRemoved,
		NewFiles:             newFileCount,
		ModifiedFiles:        modifiedFileCount,
		Commits:              commitRows,
		ExtPointsTotal:       extPointsTotal,
		HasVersionComparison: hasVersionComparison,
		PrevBase:             prevBase,
		ExtPointsLink:        lb.RootToRoot("Extension-Points"),
		MESSLink:             lb.RootToRoot("MESS-Artificial-Finality"),
		ECIP1017Link:         lb.RootToRoot("ECIP-1017-Monetary-Policy"),
		ForksLink:            lb.RootToRoot("ETC-Forks"),
		ArchitectureLink:     lb.RootToRoot("Fork-Architecture"),
		PurgesLink:           lb.RootToRoot("Upstream-Purges"),
		CodeChangesLink:      lb.RootToRoot("Code-Changes"),
		CoverageLink:         lb.RootToRoot("Coverage"),
		Subsystems:           subsystemSummary,
		VersionCompLink:      lb.RootToRoot("Version-Comparison"),
		TestStatusLink:       lb.RootToRoot("Test-Status"),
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
	// PoW-Code-Mapping.md is the legacy GitHub-wiki index; in mkdocs the per-subsystem
	// pages + Code Changes overview replace it, so only emit it in wiki mode.
	if !lb.IsMkdocs() {
		powFile, err := os.Create(filepath.Join(outputRoot, lb.PageFilename("PoW-Code-Mapping")))
		if err != nil {
			log.Fatalf("Failed to create PoW-Code-Mapping.md: %v", err)
		}
		if err := powMappingTmpl.Execute(powFile, powData); err != nil {
			log.Fatalf("Failed to execute PoW mapping template: %v", err)
		}
		powFile.Close()
	}

	// ================================================================
	// Generate Test-Status.md
	// ================================================================

	if len(mapping.SkippedTests) > 0 || *testPassed > 0 || *testFailed > 0 {
		skippedCount := 0
		for _, g := range mapping.SkippedTests {
			skippedCount += len(g.Tests)
		}
		if *testSkipped > skippedCount {
			skippedCount = *testSkipped
		}
		// CI only supplies --test-passed/--test-failed on workflow_run deploys; a
		// manual workflow_dispatch run has neither, so say so instead of inventing
		// numbers (previously a hardcoded passingSuites fallback did exactly that).
		ciAvailable := *testPassed > 0 || *testFailed > 0
		testData := TestStatusData{
			Repo:          mapping.Repo,
			Passing:       *testPassed,
			Failed:        *testFailed,
			Skipped:       skippedCount,
			Total:         *testPassed + *testFailed + skippedCount,
			CIAvailable:   ciAvailable,
			IsMkdocs:      lb.IsMkdocs(),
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
		log.Printf("Test-Status.md generated: %d passing, %d failed, %d skipped (CI data available: %v)", *testPassed, *testFailed, skippedCount, ciAvailable)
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
			PowCategories:         homeCategories,
			FileCategories:        sidebarFileCategories,
			HasVersionComparison:  hasVersionComparison,
			HomeLink:              lb.RootToRoot("Home"),
			PowMappingLink:        lb.RootToRoot("PoW-Code-Mapping"),
			ExtPointsLink:         lb.RootToRoot("Extension-Points"),
			MESSLink:              lb.RootToRoot("MESS-Artificial-Finality"),
			ECIP1017Link:          lb.RootToRoot("ECIP-1017-Monetary-Policy"),
			ForksLink:             lb.RootToRoot("ETC-Forks"),
			CoreGethMigrationLink: lb.RootToRoot("Migrating-From-Core-Geth"),
			ArchitectureLink:      lb.RootToRoot("Fork-Architecture"),
			VersionCompLink:       lb.RootToRoot("Version-Comparison"),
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
		generateMkdocsYml(*outDir, subsystemNav, hasVersionComparison, mapping.Repo)
		generateMakefile(*outDir)
		generateWikiIndex(*outDir, mapping.Repo)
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

// goModRequires returns the module paths go.mod requires at ref, and whether each
// is a direct requirement.
func goModRequires(repoRoot, ref string) map[string]bool {
	out, err := exec.Command("git", "-C", repoRoot, "show", ref+":go.mod").Output()
	if err != nil {
		log.Printf("WARNING: dependency check: reading go.mod at %s: %v", ref, err)
		return nil
	}
	reqs := make(map[string]bool)
	inBlock := false
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "require ("):
			inBlock = true
			continue
		case inBlock && t == ")":
			inBlock = false
			continue
		case strings.HasPrefix(t, "require "):
			t = strings.TrimPrefix(t, "require ")
		case !inBlock:
			continue
		}
		if f := strings.Fields(t); len(f) >= 2 {
			reqs[f[0]] = !strings.Contains(t, "// indirect")
		}
	}
	return reqs
}

// checkForkDependencies warns about direct requirements the fork adds over its
// upstream base that fork-changelog.yaml's go.mod notes do not name.
func checkForkDependencies(repoRoot string, changelog ForkChangelog) {
	base := goModRequires(repoRoot, changelog.BaseCommit)
	curr := goModRequires(repoRoot, "HEAD")
	if base == nil || curr == nil {
		return
	}
	var notes string
	for _, cat := range changelog.FileCategories {
		for _, f := range cat.Files {
			if f.Path == "go.mod" {
				notes += f.Notes
			}
		}
	}
	for mod, direct := range curr {
		if !direct || base[mod] {
			continue
		}
		if !strings.Contains(notes, mod) {
			log.Printf("WARNING: dependency check: go.mod requires %s directly, which %s does not; name it in fork-changelog.yaml's go.mod notes", mod, changelog.BaseCommit)
		}
	}
}

// checkUnusedRevivals warns about functions taken from core-geth that nothing else
// in the tree refers to. Pre-purge revivals are left alone, since they are kept
// literal, API included. Methods with exported names are skipped: RPC and
// interface methods are reached by reflection or dispatch.
func checkUnusedRevivals(repoRoot string, mapping Mapping) {
	for _, cat := range mapping.Categories {
		for _, e := range cat.Mappings {
			if e.Original == nil || e.Original.Source != "core_geth" {
				continue
			}
			if e.Kind != "" && e.Kind != DeclFunc {
				continue
			}
			name := e.Current.Func
			if name == "" || e.Current.Receiver != "" && ast.IsExported(name) ||
				strings.HasSuffix(e.Current.File, "_test.go") {
				continue
			}
			out, _ := exec.Command("git", "-C", repoRoot, "grep", "-hw", name, "HEAD", "--", "*.go").Output()
			refs := 0
			for _, line := range strings.Split(string(out), "\n") {
				t := strings.TrimSpace(line)
				if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "func "+name+"(") || strings.HasPrefix(t, "func (") && strings.Contains(t, ") "+name+"(") {
					continue
				}
				refs++
			}
			if refs == 0 {
				log.Printf("WARNING: unused revival: %s (%s) is never referenced", name, e.Current.File)
			}
		}
	}
}
