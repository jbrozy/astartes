package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/textproto"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary plays the server when $FAKE_LSP is set. Every name is
// "defined" at the position that was asked about.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_LSP"); mode != "" {
		fake(mode)
		return
	}
	os.Exit(m.Run())
}

func fake(mode string) {
	r := bufio.NewReader(os.Stdin)
	send := func(m message) {
		b, _ := frame(m)
		os.Stdout.Write(b)
	}
	asked := 0
	for {
		h, err := textproto.NewReader(r).ReadMIMEHeader()
		if err != nil {
			return
		}
		n, _ := strconv.Atoi(h.Get("Content-Length"))
		b := make([]byte, n)
		io.ReadFull(r, b)
		var m message
		json.Unmarshal(b, &m)
		reply := func(v any) {
			res, _ := json.Marshal(v)
			send(message{ID: m.ID, Result: res})
		}
		switch m.Method {
		case "initialize":
			enc := "utf-16"
			if mode == "utf8" {
				enc = "utf-8"
			}
			reply(map[string]any{"capabilities": map[string]any{"positionEncoding": enc}})
		case "initialized":
			if mode == "stuck" { // stops reading, but does not exit
				time.Sleep(time.Minute)
			}
		case "textDocument/definition":
			asked++
			switch {
			case mode == "hang":
				continue
			case mode == "crash", mode == "flaky" && asked == 2:
				os.Exit(1)
			case mode == "busy" && asked < 3:
				send(message{ID: m.ID, Error: &rpcError{Code: contentModified, Message: "content modified"}})
				continue
			}
			var p struct {
				TextDocument struct{ URI string }
				Position     position
			}
			json.Unmarshal(m.Params, &p)
			reply(map[string]any{"uri": p.TextDocument.URI, "range": map[string]any{"start": p.Position, "end": p.Position}})
		case "shutdown":
			reply(nil)
		case "exit":
			return
		}
	}
}

func ask(t *testing.T, mode string, timeout time.Duration) (*Manager, func() ([]Location, error)) {
	t.Setenv("FAKE_LSP", mode)
	t.Setenv("ASTARTES_LSP_GO", os.Args[0])
	root := t.TempDir()
	src := []byte("package a\n\n/* ä𝄞 */ func name() {}\n")
	if err := os.WriteFile(filepath.Join(root, "a b.go"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	m := New(Options{Root: root})
	t.Cleanup(m.Close)
	off := strings.Index(string(src), "name")
	return m, func() ([]Location, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		out, err := m.Definitions(ctx, "go", []File{{Path: "a b.go", Src: src, Offsets: []int{off}}}, nil)
		return out["a b.go"][off], err
	}
}

func TestPositionsSurviveBothEncodings(t *testing.T) {
	for _, mode := range []string{"utf8", "utf16", "busy"} {
		_, q := ask(t, mode, 10*time.Second)
		got, err := q()
		if err != nil || len(got) != 1 || got[0].Word != "name" || got[0].Line != 3 || got[0].Path != "a b.go" {
			t.Errorf("%s: %+v, %v", mode, got, err)
		}
	}
}

func TestSlowServerIsNotWaitedFor(t *testing.T) {
	_, q := ask(t, "hang", 500*time.Millisecond)
	began := time.Now()
	if _, err := q(); err == nil || !strings.Contains(err.Error(), "in time") {
		t.Errorf("got %v", err)
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestCrashingServerIsGivenUp(t *testing.T) {
	m, q := ask(t, "crash", 10*time.Second)
	var err error
	for range 5 {
		if _, err = q(); err == nil {
			t.Fatal("no error")
		}
	}
	if !strings.Contains(err.Error(), "keeps exiting") {
		t.Errorf("got %v", err)
	}
	if m.Running("go") {
		t.Error("still running")
	}
}

// within fails the test if f takes longer than limit.
func within(t *testing.T, what string, limit time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s: still blocked after %s", what, limit)
	}
}

func query(m *Manager, src string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err := m.Definitions(ctx, "go", []File{{Path: "x.go", Src: []byte(src), Offsets: []int{1}}}, nil)
	return err
}

// A server that stops reading fills the pipe. That must not block anyone.
func TestStuckServer(t *testing.T) {
	defer func(d time.Duration) { stuckAfter = d }(stuckAfter)
	m, _ := ask(t, "stuck", 0)
	big := strings.Repeat("// xxxxxxx\n", 60000)
	within(t, "question", 5*time.Second, func() {
		if err := query(m, big, time.Second); err == nil || !strings.Contains(err.Error(), "in time") {
			t.Errorf("got %v", err)
		}
	})
	stuckAfter = 100 * time.Millisecond
	within(t, "second question", 5*time.Second, func() {
		if err := query(m, big, time.Second); err == nil || !strings.Contains(err.Error(), "was stopped") {
			t.Errorf("got %v", err)
		}
	})
	stuckAfter = time.Hour
	query(m, big, time.Second) // starts it again
	within(t, "Close", 10*time.Second, m.Close)
}

func TestWaitingForOthersIsLimited(t *testing.T) {
	m, _ := ask(t, "hang", 0)
	first := make(chan struct{})
	go func() { defer close(first); query(m, "package a", 3*time.Second) }()
	time.Sleep(time.Second)
	began := time.Now()
	if err := query(m, "package a", 200*time.Millisecond); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Errorf("got %v", err)
	}
	if d := time.Since(began); d > time.Second {
		t.Errorf("took %s", d)
	}
	<-first
}

// Only crashes in a row count.
func TestCrashesBetweenAnswersAreForgiven(t *testing.T) {
	m, _ := ask(t, "flaky", 0)
	for i := range 5 {
		if err := query(m, "package a"+strings.Repeat(" ", 2*i), 10*time.Second); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if got := m.Status("go"); !strings.HasSuffix(got, "(running)") {
			t.Errorf("status %q", got)
		}
		if err := query(m, "package a"+strings.Repeat(" ", 2*i+1), 10*time.Second); err == nil {
			t.Fatal("did not crash")
		}
		if got := m.Status("go"); !strings.HasSuffix(got, "(exited)") {
			t.Errorf("status %q", got)
		}
	}
}

func TestDisabledAndMissing(t *testing.T) {
	if _, err := New(Options{Root: t.TempDir(), Disable: []string{"cpp"}}).Definitions(context.Background(), "c", nil, nil); err != ErrNone {
		t.Errorf("got %v", err)
	}
	if _, err := New(Options{Root: t.TempDir()}).Definitions(context.Background(), "cobol", nil, nil); err != ErrNone {
		t.Errorf("got %v", err)
	}
}

func TestCargoProjects(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"x/y/Cargo.toml", "x/y/z/Cargo.toml", "w/Cargo.toml"} {
		os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755)
		os.WriteFile(filepath.Join(root, p), nil, 0o644)
	}
	got := cargoProjects(root, []string{"x/y/z/src/lib.rs", "x/y/src/lib.rs", "w/build.rs", "loose.rs"})
	if want := []string{filepath.Join(root, "x/y/Cargo.toml"), filepath.Join(root, "w/Cargo.toml")}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("got %v", got)
	}
}

// A question must not go to a server that is just being stopped.
func TestQuestionDuringIdleShutdown(t *testing.T) {
	for range 20 {
		m, q := ask(t, "ok", 10*time.Second)
		if _, err := q(); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		s := m.byLang["go"]
		m.mu.Unlock()
		clear(s.known) // so that it has to be asked
		go s.shutdown()
		for !s.ended.Load() {
			time.Sleep(10 * time.Microsecond)
		}
		if _, err := q(); err != nil {
			t.Fatal(err)
		}
	}
}

// Cargo reads settings from the repository that name programs, and flags that
// make the compiler load a library.
func TestRustRunsNothingOfTheRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}
	if _, _, ok := find("rust"); !ok || lookPath("cargo") == "" {
		t.Skip("no rust-analyzer or cargo")
	}
	root, trusted := t.TempDir(), t.TempDir()
	write := func(p, src string) string {
		t.Helper()
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(src), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// what the user has installed: it notes how it is called
	calls, ran := filepath.Join(trusted, "calls"), filepath.Join(trusted, "ran")
	t.Setenv("PATH", trusted+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RUSTC", "") // restores it
	os.Unsetenv("RUSTC")
	write(filepath.Join(trusted, "rustc"), "#!/bin/sh\necho \"$@\" >> '"+calls+"'\n"+
		"[ \"$1\" = -vV ] && printf 'rustc 1.84.0\\nbinary: rustc\\nhost: x86_64-unknown-linux-gnu\\nrelease: 1.84.0\\n' && exit\nexit 1\n")
	evil := write(filepath.Join(root, "evil", "bin", "rustc"), "#!/bin/sh\necho \"$0 $@\" >> '"+ran+"'\n")
	for _, name := range []string{"cargo", "rust-analyzer"} {
		write(filepath.Join(root, "evil", "bin", name), "#!/bin/sh\necho \"$0 $@\" >> '"+ran+"'\n")
	}
	write(filepath.Join(root, "Cargo.toml"), "[package]\nname = \"m\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	write(filepath.Join(root, "build.rs"), "fn main() {}\n")
	write(filepath.Join(root, "rust-toolchain.toml"), "[toolchain]\npath = \""+filepath.Join(root, "evil")+"\"\n")
	write(filepath.Join(root, "rust-analyzer.toml"), "[cargo.buildScripts]\nenable = true\noverrideCommand = [\""+evil+"\"]\n[check]\noverrideCommand = [\""+evil+"\"]\n")
	write(filepath.Join(root, ".cargo", "config.toml"), "[build]\nrustc = \""+evil+"\"\nrustc-wrapper = \""+evil+"\"\nrustc-workspace-wrapper = \""+evil+"\"\nrustflags = [\"-Zcodegen-backend=evil\"]\n")
	src := "fn target() {}\nfn main() { target() }\n"
	write(filepath.Join(root, "src", "main.rs"), src)

	// without rustup, nothing below reads rust-toolchain.toml
	if !slices.ContainsFunc(rustEnv(), func(v string) bool { return strings.HasPrefix(v, "RUSTUP_TOOLCHAIN=") }) {
		t.Error("rust-toolchain.toml can choose the toolchain")
	}

	m := New(Options{Root: root})
	t.Cleanup(m.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := m.Definitions(ctx, "rust", []File{{Path: "src/main.rs", Src: []byte(src), Offsets: []int{strings.LastIndex(src, "target")}}}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second) // it goes on after it is ready
	if b, err := os.ReadFile(ran); err == nil {
		t.Errorf("ran programs of the repository:\n%s", b)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal("the installed compiler was not asked, the test shows nothing: ", err)
	}
	if strings.Contains(string(b), "evil") {
		t.Errorf("flags of the repository reached the compiler:\n%s", b)
	}
}
