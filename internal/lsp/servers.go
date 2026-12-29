package lsp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// spec describes a language server and the settings it needs here.
type spec struct {
	name string
	args []string
	env  []string
	// dynamicEnv adds variables that depend on this machine.
	dynamicEnv func() []string
	install    string
	// settings is sent as initializationOptions and returned, by section, for
	// workspace/configuration requests.
	settings func(root string, files []string) map[string]any
	// quiescent servers answer with nothing until they report that they are
	// done loading (experimental/serverStatus).
	quiescent bool
	// confirm is a request that finds nothing where the server has not analysed
	// the code. clangd answers there too, with a textual search for the name.
	confirm string
	// parallel is the number of files asked about at the same time.
	parallel int
}

// The servers per language, best first. Nothing here may download anything or
// run code of the repository: the index is also used on code nobody has
// reviewed. That is why proc macros and build scripts are off for Rust, and
// why Python environments are read, but their interpreter is not started.
// Cargo and rustc do run, see rustEnv.
var servers = map[string][]spec{
	"go": {{name: "gopls", env: []string{"GOPROXY=off"}, parallel: 16,
		install: "go install golang.org/x/tools/gopls@latest",
		settings: func(string, []string) map[string]any {
			return map[string]any{"gopls": map[string]any{"diagnosticsTrigger": "Save"}}
		}}},
	"rust": {{name: "rust-analyzer", env: []string{"CARGO_NET_OFFLINE=true"}, parallel: 16, quiescent: true,
		dynamicEnv: rustEnv,
		install:    "rustup component add rust-analyzer",
		settings:   rustSettings}},
	// The background index would write .cache/clangd into the repository. It
	// is not needed: every file asked about is opened.
	"c": {{name: "clangd", args: []string{"--background-index=false", "--log=error"}, parallel: 6,
		confirm: "textDocument/symbolInfo",
		install: "e.g. brew install llvm, apt install clangd"}},
	"python": {
		{name: "basedpyright-langserver", args: []string{"--stdio"}, parallel: 16, install: "pip install basedpyright", settings: pythonSettings},
		{name: "pyright-langserver", args: []string{"--stdio"}, parallel: 16, install: "npm install -g pyright", settings: pythonSettings},
	},
}

// extensions are the source files a server of each language reads.
var extensions = map[string][]string{
	"go":     {".go"},
	"rust":   {".rs"},
	"c":      {".c", ".h", ".cc", ".cpp", ".cxx", ".c++", ".hpp", ".hh", ".hxx", ".h++", ".ipp", ".tpp", ".inl"},
	"python": {".py", ".pyi"},
}

// foreignDirs hold installed packages and build output, often many thousand
// files. They are not watched for changes.
var foreignDirs = []string{"node_modules", "target", "venv", "env", "site-packages", "__pycache__"}

// rustEnv keeps a repository from choosing the programs that rust-analyzer
// starts. It asks cargo about the project, and cargo reads .cargo/config.toml,
// which can name a compiler, a wrapper around it, or flags that load a library
// into it. rustup reads rust-toolchain.toml, which can name any directory or a
// toolchain to download. The environment has precedence over all of these.
func rustEnv() []string {
	env := []string{"RUSTC_WRAPPER=", "RUSTC_WORKSPACE_WRAPPER=", "CARGO_ENCODED_RUSTFLAGS=", "RUSTUP_AUTO_INSTALL=0"}
	rustc := os.Getenv("RUSTC")
	if rustc == "" {
		rustc = lookPath("rustc")
	}
	if rustc == "" {
		rustc = "rustc" // fails, but it is not the repository's
	}
	// The toolchain is looked up outside the repository. Without one, a name
	// that cannot be installed makes rustup fail.
	toolchain := "astartes-found-none"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rustc, "--print", "sysroot")
	cmd.Dir = string(filepath.Separator)
	cmd.Env = append(os.Environ(), "RUSTUP_AUTO_INSTALL=0")
	cmd.WaitDelay = time.Second
	if out, err := cmd.Output(); err == nil {
		if root := strings.TrimSpace(string(out)); filepath.IsAbs(root) {
			toolchain = root
			if filepath.Base(filepath.Dir(root)) == "toolchains" {
				toolchain = filepath.Base(root) // as rustup names it
			}
			if p := filepath.Join(root, "bin", filepath.Base(rustc)); isProgram(p) {
				rustc = p // not the proxy of rustup
			}
		}
	}
	return append(env, "RUSTC="+rustc, "RUSTUP_TOOLCHAIN="+toolchain)
}

func rustSettings(root string, files []string) map[string]any {
	s := map[string]any{
		"cargo":        map[string]any{"buildScripts": map[string]any{"enable": false}},
		"procMacro":    map[string]any{"enable": false},
		"checkOnSave":  false,
		"cachePriming": map[string]any{"enable": false},
		"files":        map[string]any{"watcher": "client"},
	}
	// rust-analyzer looks for Cargo.toml in the root and one level below
	if _, err := os.Stat(filepath.Join(root, "Cargo.toml")); err != nil {
		if l := cargoProjects(root, files); len(l) > 0 {
			s["linkedProjects"] = l
		}
	}
	return map[string]any{"rust-analyzer": s}
}

// cargoProjects finds the outermost Cargo.toml above each Rust file.
func cargoProjects(root string, files []string) []string {
	var out []string
	top := map[string]string{} // directory -> outermost manifest, "" if none
	var find func(dir string) string
	find = func(dir string) string {
		if m, ok := top[dir]; ok {
			return m
		}
		m := ""
		if dir != "." {
			m = find(filepath.Dir(dir))
		}
		if m == "" {
			p := filepath.Join(root, dir, "Cargo.toml")
			if _, err := os.Stat(p); err == nil {
				m = p
			}
		}
		top[dir] = m
		return m
	}
	for _, f := range files {
		if strings.HasSuffix(f, ".rs") {
			if m := find(filepath.Dir(filepath.FromSlash(f))); m != "" && !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out
}

func pythonSettings(root string, _ []string) map[string]any {
	var extra []string
	for _, venv := range []string{os.Getenv("VIRTUAL_ENV"), filepath.Join(root, ".venv"), filepath.Join(root, "venv")} {
		if venv != "" && len(extra) == 0 {
			extra, _ = filepath.Glob(filepath.Join(venv, "lib", "python*", "site-packages"))
			if len(extra) == 0 {
				extra, _ = filepath.Glob(filepath.Join(venv, "Lib", "site-packages"))
			}
		}
	}
	a := map[string]any{"typeCheckingMode": "off", "diagnosticMode": "openFilesOnly", "autoSearchPaths": true, "useLibraryCodeForTypes": true}
	if len(extra) > 0 {
		a["extraPaths"] = extra
	}
	return map[string]any{"python": map[string]any{"analysis": a}, "basedpyright": map[string]any{"analysis": a}}
}

// find picks the installed server for a language. $ASTARTES_LSP_GO, _RUST, _C
// and _PYTHON override the command. A file in the repository cannot, or else
// opening a foreign repository could start any program.
func find(lang string) (spec, []string, bool) {
	specs := servers[lang]
	if len(specs) == 0 {
		return spec{}, nil, false
	}
	if cmd := strings.Fields(os.Getenv("ASTARTES_LSP_" + strings.ToUpper(lang))); len(cmd) > 0 {
		base := strings.TrimSuffix(filepath.Base(cmd[0]), ".exe")
		for _, s := range specs {
			if s.name == base {
				if len(cmd) == 1 {
					cmd = append(cmd, s.args...)
				}
				return s, cmd, true
			}
		}
		return spec{name: base, parallel: 4}, cmd, true
	}
	for _, s := range specs {
		if p := lookPath(s.name); p != "" {
			return s, append([]string{p}, s.args...), true
		}
	}
	return specs[len(specs)-1], nil, false
}

// lookPath searches $PATH, then the places where the package managers of the
// languages install tools. Programs started from a GUI often lack them.
func lookPath(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	dirs := []string{os.Getenv("GOBIN")}
	for _, d := range filepath.SplitList(os.Getenv("GOPATH")) {
		dirs = append(dirs, filepath.Join(d, "bin"))
	}
	if home != "" {
		for _, d := range []string{"go/bin", ".cargo/bin", ".local/bin", ".local/share/nvim/mason/bin"} {
			dirs = append(dirs, filepath.Join(home, filepath.FromSlash(d)))
		}
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/opt/homebrew/opt/llvm/bin", "/usr/local/opt/llvm/bin")
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			continue
		}
		if p := filepath.Join(d, name); isProgram(p) {
			return p
		}
	}
	return ""
}

func isProgram(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && (runtime.GOOS == "windows" || st.Mode()&0o111 != 0)
}
