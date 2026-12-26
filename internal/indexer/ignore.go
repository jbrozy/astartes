package indexer

import (
	"bufio"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var defaultIgnoredDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, ".astartes": true, "node_modules": true, "target": true,
	"build": true, "dist": true, "out": true, ".venv": true, "venv": true, "env": true, "__pycache__": true,
	".mypy_cache": true, ".pytest_cache": true, ".tox": true, ".idea": true, ".vscode": true, ".cache": true,
	"vendor": true, ".eggs": true, "site-packages": true, ".gradle": true, "bazel-out": true, ".ccls-cache": true,
	".clangd": true, "CMakeFiles": true,
}

// ignorer implements gitignore semantics:
//   - .gitignore files in every directory (patterns relative to that dir),
//     plus .git/info/exclude, .astartesignore and config patterns at the root
//   - "#" comments, "\" escapes, trailing-space trimming
//   - "!" negation (last matching rule wins; deeper files override higher)
//   - trailing "/" matches directories only
//   - a "/" at the start or in the middle anchors the pattern to its dir;
//     otherwise it matches at any depth
//   - "*", "?", "[...]" (with "!"/"^" negation) and "**" ("**/x", "x/**",
//     "a/**/b")
//
// As in git, a file inside an ignored directory cannot be re-included:
// ignored directories are not descended into.
type ignorer struct {
	root  string
	extra []rule // root-level rules from config / exclude files

	mu     sync.Mutex
	perDir map[string][]rule // dir (rel) -> rules of its .gitignore
}

type rule struct {
	re      *regexp.Regexp
	neg     bool
	dirOnly bool
	base    string // directory the rule is relative to ("" = root)
}

func newIgnorer(root string, extra []string) *ignorer {
	ig := &ignorer{root: root, perDir: map[string][]rule{}}
	for _, f := range []string{filepath.Join(root, ".git", "info", "exclude"), filepath.Join(root, ".astartesignore")} {
		ig.extra = append(ig.extra, readRules(f, "")...)
	}
	for _, p := range extra {
		if r, ok := parseRule(p, ""); ok {
			ig.extra = append(ig.extra, r)
		}
	}
	return ig
}

func readRules(file, base string) []rule {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	var rules []rule
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if r, ok := parseRule(sc.Text(), base); ok {
			rules = append(rules, r)
		}
	}
	return rules
}

// parseRule converts one gitignore line into a rule.
func parseRule(line, base string) (rule, bool) {
	line = strings.TrimSuffix(line, "\r")
	// trailing spaces are ignored unless escaped
	for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, "\\ ") {
		line = line[:len(line)-1]
	}
	if line == "" || strings.HasPrefix(line, "#") {
		return rule{}, false
	}
	r := rule{base: base}
	if strings.HasPrefix(line, "!") {
		r.neg = true
		line = line[1:]
	} else if strings.HasPrefix(line, `\!`) || strings.HasPrefix(line, `\#`) {
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly = true
		line = strings.TrimSuffix(line, "/")
	}
	if line == "" {
		return rule{}, false
	}
	anchored := strings.Contains(line, "/")
	line = strings.TrimPrefix(line, "/")
	body := globToRegex(line)
	if anchored {
		r.re = regexp.MustCompile("^" + body + "$")
	} else {
		r.re = regexp.MustCompile("(?:^|/)" + body + "$")
	}
	return r, true
}

// globToRegex translates a gitignore glob into a regular expression.
func globToRegex(g string) string {
	var b strings.Builder
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch c {
		case '*':
			if i+1 < len(g) && g[i+1] == '*' {
				atStart := i == 0 || g[i-1] == '/'
				j := i + 2
				if atStart && j == len(g) {
					b.WriteString(".*") // trailing "**": everything inside
					i = j - 1
					continue
				}
				if atStart && j < len(g) && g[j] == '/' {
					b.WriteString("(?:.*/)?") // "**/": zero or more directories
					i = j
					continue
				}
				b.WriteString("[^/]*") // other "**" act like "*"
				i++
				continue
			}
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := i + 1
			if j < len(g) && (g[j] == '!' || g[j] == '^') {
				j++
			}
			if j < len(g) && g[j] == ']' {
				j++
			}
			for j < len(g) && g[j] != ']' {
				j++
			}
			if j >= len(g) {
				b.WriteString(`\[`)
				continue
			}
			class := g[i+1 : j]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i = j
		case '\\':
			if i+1 < len(g) {
				i++
				b.WriteString(regexp.QuoteMeta(string(g[i])))
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

// dirRules returns (and caches) the rules of dir's .gitignore.
func (ig *ignorer) dirRules(dir string) []rule {
	ig.mu.Lock()
	defer ig.mu.Unlock()
	if r, ok := ig.perDir[dir]; ok {
		return r
	}
	base := dir
	if base == "." {
		base = ""
	}
	r := readRules(filepath.Join(ig.root, filepath.FromSlash(dir), ".gitignore"), base)
	ig.perDir[dir] = r
	return r
}

// invalidate drops cached rules (a .gitignore changed).
func (ig *ignorer) invalidate() {
	ig.mu.Lock()
	ig.perDir = map[string][]rule{}
	ig.mu.Unlock()
}

// match evaluates rules for rel alone (not its parents); the last matching
// rule decides.
func (ig *ignorer) match(rel string, isDir bool) bool {
	base := path.Base(rel)
	if isDir && (defaultIgnoredDirs[base] || strings.HasPrefix(base, "cmake-build-")) {
		return true
	}
	ignored := false
	apply := func(rules []rule) {
		for _, r := range rules {
			if r.dirOnly && !isDir {
				continue
			}
			p := rel
			if r.base != "" {
				if !strings.HasPrefix(rel, r.base+"/") {
					continue
				}
				p = rel[len(r.base)+1:]
			}
			if r.re.MatchString(p) {
				ignored = !r.neg
			}
		}
	}
	apply(ig.extra)
	// .gitignore files from the root down to the parent directory
	dirs := []string{"."}
	parent := path.Dir(rel)
	if parent != "." {
		parts := strings.Split(parent, "/")
		for i := range parts {
			dirs = append(dirs, strings.Join(parts[:i+1], "/"))
		}
	}
	for _, d := range dirs {
		apply(ig.dirRules(d))
	}
	return ignored
}

// ignored reports whether rel should be skipped. During a walk parents are
// already known to be included; checkParents also tests every ancestor
// (used for single paths reported by the watcher).
func (ig *ignorer) ignored(rel string, isDir bool) bool {
	return ig.match(rel, isDir)
}

// ignoredPath tests rel and all of its ancestor directories.
func (ig *ignorer) ignoredPath(rel string, isDir bool) bool {
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		if ig.match(strings.Join(parts[:i], "/"), true) {
			return true
		}
	}
	return ig.match(rel, isDir)
}
