package indexer

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGitignore(t *testing.T) {
	root := t.TempDir()
	write := func(p, s string) {
		full := filepath.Join(root, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(s), 0o644)
	}
	write(".gitignore", "# comment\n*.gen.c\n!keep.gen.c\n/rootonly.c\nlogs/\ndocs/**/*.py\n**/tmp/*.rs\nfoo/**\n\\#hash.c\nspace\\ .c\n[abc]x.c\n")
	write("sub/.gitignore", "!*.gen.c\nlocal.c\n")
	write(".git/info/exclude", "excluded.c\n")
	ig := newIgnorer(root, []string{"cfg_ignored.c"})
	cases := []struct {
		path string
		dir  bool
		want bool
	}{
		{"a.gen.c", false, true},
		{"keep.gen.c", false, false},   // negation
		{"x/keep.gen.c", false, false}, // negation at depth
		{"sub/b.gen.c", false, false},  // deeper .gitignore re-includes
		{"sub/local.c", false, true},   // rule relative to sub/
		{"local.c", false, false},      // ...but not at the root
		{"rootonly.c", false, true},    // anchored
		{"x/rootonly.c", false, false}, // anchored: not deeper
		{"logs", true, true},           // dir-only
		{"logs", false, false},         // dir-only does not match files
		{"x/logs", true, true},         // unanchored dir at depth
		{"docs/a/b/c.py", false, true}, // middle **
		{"docs/c.py", false, true},     // ** matches zero dirs
		{"a/tmp/x.rs", false, true},    // leading **
		{"tmp/x.rs", false, true},
		{"foo/a/b.c", false, true}, // trailing **
		{"foo", true, false},       // foo/** does not match foo itself
		{"#hash.c", false, true},   // escaped #
		{"space .c", false, true},  // escaped trailing space
		{"bx.c", false, true},      // character class
		{"dx.c", false, false},
		{"excluded.c", false, true},    // .git/info/exclude
		{"cfg_ignored.c", false, true}, // astartes.json ignore
		{"node_modules", true, true},   // defaults
	}
	for _, c := range cases {
		if got := ig.ignored(c.path, c.dir); got != c.want {
			t.Errorf("ignored(%q, dir=%v) = %v, want %v", c.path, c.dir, got, c.want)
		}
	}
	if !ig.ignoredPath("logs/x.c", false) {
		t.Error("file inside ignored dir must be ignored")
	}
}

func TestGitignoreReinclude(t *testing.T) {
	ig := newIgnorer(t.TempDir(), []string{"third_party/*", "!third_party/ours/"})
	if ig.ignoredPath("third_party/ours/a.c", false) {
		t.Error("third_party/ours must be re-included")
	}
	if !ig.ignoredPath("third_party/theirs/a.c", false) {
		t.Error("third_party/theirs must stay ignored")
	}
	ig2 := newIgnorer(t.TempDir(), []string{"third_party/", "!third_party/ours/"})
	if !ig2.ignoredPath("third_party/ours/a.c", false) {
		t.Error("git cannot re-include inside an excluded directory")
	}
}
