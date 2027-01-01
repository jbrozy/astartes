// Package lsp asks the language servers of the ecosystems (gopls,
// rust-analyzer, clangd, pyright) what a name in the source means.
//
// Servers are optional and started on first use. Only go-to-definition is
// used: the index knows every place where a name occurs, the server knows
// which symbol each of them is.
package lsp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Options configure a Manager.
type Options struct {
	Root string
	Log  *log.Logger
	// Disable lists languages (go, rust, c, python) that get no server.
	Disable []string
	// Files returns the indexed files with a stamp that changes with their
	// content, and a number that changes with any of them. It returns no files
	// if the number is still since.
	Files func(since uint64) (gen uint64, files map[string]string)
}

// File is a set of places in one file to ask about.
type File struct {
	Path    string // relative to the root, with slashes
	Src     []byte
	Offsets []int
}

// Location is where a name is defined.
type Location struct {
	Path   string // relative to the root, "" if outside
	Line   int    // from 1
	Offset int
	Word   string // the identifier written there
}

// ErrNone is returned if there is no server for a language.
var ErrNone = errors.New("no language server")

const (
	maxOpen   = 64
	idleAfter = 15 * time.Minute
)

var (
	// stuckAfter is how long a server may leave its input unread.
	stuckAfter = 10 * time.Second
	// rescanAfter limits how often the files outside the index are checked:
	// one view can ask many batches of questions.
	rescanAfter = time.Second
)

// Manager starts and keeps one server per language.
type Manager struct {
	opt    Options
	real   string // root without symlinks
	mu     sync.Mutex
	byLang map[string]*server
	closed bool
}

// New returns a manager. No server is started yet.
func New(o Options) *Manager {
	if abs, err := filepath.Abs(o.Root); err == nil {
		o.Root = abs
	}
	m := &Manager{opt: o, real: o.Root, byLang: map[string]*server{}}
	if r, err := filepath.EvalSymlinks(o.Root); err == nil {
		m.real = r
	}
	return m
}

// server is a running language server.
type server struct {
	m     *Manager
	lang  string
	spec  spec
	cmd   *exec.Cmd
	conn  *conn
	utf8  bool
	ready chan struct{} // closed when it can answer, or failed
	err   error         // set before ready is closed
	once  sync.Once
	stop  context.CancelFunc
	idle  *time.Timer
	ended atomic.Bool // stopped on purpose
	fails int         // crashes in a row before this start
	fine  atomic.Bool // has answered a whole batch

	settings map[string]any

	batch chan struct{} // holds one token: one batch of questions at a time
	gen   uint64
	files map[string]string // indexed files
	// other source files, which the server reads as well: ignored or too large
	outside map[string]string
	scanned time.Time
	project map[string]string   // files that configure the project, with a stamp
	known   map[string]*answers // by path, until any file changes
	docs    sync.Mutex
	open    map[string]*doc
	overlay map[string][]byte // files that the server sees with other content than on disk
	tick    int
}

// answers are the definitions already asked for in one version of a file.
type answers struct {
	sum [sha256.Size]byte
	at  map[int][]Location // empty if the server has no answer
}

type doc struct {
	src     []byte
	stamp   string
	version int
	used    int
}

// Name returns the server that would be used for a language.
func (m *Manager) Name(lang string) (string, error) {
	for _, d := range m.opt.Disable {
		if d == lang || d == "cpp" && lang == "c" {
			return "", ErrNone
		}
	}
	s, _, ok := find(lang)
	if !ok {
		return "", ErrNone
	}
	return s.name, nil
}

// Status describes the server of a language in a few words.
func (m *Manager) Status(lang string) string {
	s, _, ok := find(lang)
	if _, err := m.Name(lang); err != nil && ok {
		return "disabled"
	} else if s.name == "" {
		return "not supported"
	} else if !ok {
		return "no server found (" + s.install + ")"
	}
	m.mu.Lock()
	sv := m.byLang[lang]
	m.mu.Unlock()
	switch {
	case sv == nil:
		return s.name
	case !done(sv.ready):
		return s.name + " (loading)"
	case sv.err != nil:
		return s.name + " (" + sv.err.Error() + ")"
	case sv.ended.Load():
		return s.name // idle, starts again when needed
	case done(sv.conn.closed):
		return s.name + " (exited)"
	}
	return s.name + " (running)"
}

// Running reports whether the server of a language can answer now.
func (m *Manager) Running(lang string) bool {
	m.mu.Lock()
	s := m.byLang[lang]
	m.mu.Unlock()
	return s != nil && done(s.ready) && s.err == nil && !s.ended.Load() && !done(s.conn.closed)
}

// Close stops all servers.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	all := m.byLang
	m.byLang = map[string]*server{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range all {
		wg.Go(s.shutdown)
	}
	wg.Wait()
}

func done(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (m *Manager) server(lang string) (*server, error) {
	if _, err := m.Name(lang); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrNone
	}
	old := m.byLang[lang]
	fails := 0
	if old != nil {
		// Reset fails if the timer has just fired and the server will be stopped
		ended := old.ended.Load() || !old.idle.Reset(idleAfter)
		if !ended && !done(old.conn.closed) {
			return old, nil
		}
		if fails = old.fails; old.fine.Load() {
			fails = 0
		}
		if !ended {
			fails++
		}
		if fails > 2 {
			return nil, fmt.Errorf("%s keeps exiting", old.spec.name)
		}
	}
	sp, cmd, _ := find(lang)
	s, err := m.start(lang, sp, cmd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sp.name, err)
	}
	s.fails = fails
	m.byLang[lang] = s
	return s, nil
}

func (m *Manager) start(lang string, sp spec, argv []string) (*server, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = m.opt.Root
	// scripts such as pyright-langserver find their interpreter beside them
	cmd.Env = append(os.Environ(), "PATH="+os.Getenv("PATH")+string(os.PathListSeparator)+filepath.Dir(argv[0]))
	cmd.Env = append(cmd.Env, sp.env...)
	if sp.dynamicEnv != nil {
		cmd.Env = append(cmd.Env, sp.dynamicEnv()...)
	}
	cmd.WaitDelay = time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	s := &server{m: m, lang: lang, spec: sp, cmd: cmd, ready: make(chan struct{}), batch: make(chan struct{}, 1), stop: cancel, open: map[string]*doc{}, known: map[string]*answers{}}
	s.idle = time.AfterFunc(idleAfter, s.shutdown)
	if m.opt.Files != nil {
		s.gen, s.files = m.opt.Files(0)
	}
	s.rescan()
	if sp.settings != nil {
		var paths []string
		for p := range s.files {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		s.settings = sp.settings(m.opt.Root, paths)
	}
	s.conn = newConn(out, in, s.handle)
	began := time.Now()
	go func() {
		<-s.conn.closed
		cmd.Wait()
		s.finish(errors.New("exited while starting"))
	}()
	go func() {
		if err := s.initialize(ctx); err != nil {
			s.finish(err)
			cancel()
			return
		}
		if !sp.quiescent {
			s.finish(nil)
		}
		<-s.ready
		if s.err == nil && m.opt.Log != nil {
			m.opt.Log.Printf("%s ready after %s", sp.name, time.Since(began).Round(100*time.Millisecond))
		}
	}()
	return s, nil
}

// finish ends the start phase.
func (s *server) finish(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.ready)
	})
}

func (s *server) shutdown() {
	s.ended.Store(true)
	s.idle.Stop()
	defer s.stop()
	if !done(s.ready) || s.err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if s.conn.call(ctx, "shutdown", nil, nil) == nil {
		s.conn.notify("exit", nil)
		select {
		case <-s.conn.closed:
		case <-ctx.Done():
		}
	}
}

func (s *server) initialize(ctx context.Context) error {
	root := toURI(s.m.opt.Root)
	var res struct {
		Capabilities struct {
			PositionEncoding string `json:"positionEncoding"`
		} `json:"capabilities"`
		OffsetEncoding string `json:"offsetEncoding"` // clangd before 15
	}
	var options any
	for _, v := range s.settings { // the sections hold the same settings
		options = v
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := s.conn.call(ctx, "initialize", map[string]any{
		"processId":             os.Getpid(),
		"clientInfo":            map[string]any{"name": "astartes"},
		"rootUri":               root,
		"workspaceFolders":      []any{map[string]any{"uri": root, "name": filepath.Base(s.m.opt.Root)}},
		"initializationOptions": options,
		"capabilities": map[string]any{
			"general":        map[string]any{"positionEncodings": []string{"utf-8", "utf-16"}},
			"offsetEncoding": []string{"utf-8", "utf-16"},
			"window":         map[string]any{"workDoneProgress": true},
			"workspace": map[string]any{"configuration": true, "workspaceFolders": true,
				"didChangeWatchedFiles": map[string]any{"dynamicRegistration": true}},
			"textDocument": map[string]any{"definition": map[string]any{"linkSupport": false}, "synchronization": map[string]any{}},
			"experimental": map[string]any{"serverStatusNotification": true},
		},
	}, &res)
	if err != nil {
		return err
	}
	s.utf8 = res.Capabilities.PositionEncoding == "utf-8" || res.OffsetEncoding == "utf-8"
	if err := s.conn.notify("initialized", map[string]any{}); err != nil {
		return err
	}
	return s.conn.notify("workspace/didChangeConfiguration", map[string]any{"settings": s.settings})
}

// handle serves what the server asks of its client.
func (s *server) handle(method string, params json.RawMessage) any {
	switch method {
	case "workspace/configuration":
		var p struct {
			Items []struct {
				Section string `json:"section"`
			} `json:"items"`
		}
		json.Unmarshal(params, &p)
		out := make([]any, len(p.Items))
		for i, it := range p.Items {
			out[i] = section(s.settings, it.Section)
		}
		return out
	case "workspace/workspaceFolders":
		return []any{map[string]any{"uri": toURI(s.m.opt.Root), "name": filepath.Base(s.m.opt.Root)}}
	case "workspace/applyEdit":
		return map[string]any{"applied": false}
	case "experimental/serverStatus":
		var p struct {
			Quiescent bool `json:"quiescent"`
		}
		if json.Unmarshal(params, &p) == nil && p.Quiescent {
			s.finish(nil)
		}
	}
	return nil
}

func section(v any, path string) any {
	for _, k := range strings.Split(path, ".") {
		if path == "" {
			break
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// Definitions returns where the names at the given places are defined, by path
// and offset. Places the server has no answer for are absent. When ctx ends,
// it returns what is known so far together with an error; a server that is
// still loading goes on in the background. Overlay is the content of files that
// differ from the disk.
func (m *Manager) Definitions(ctx context.Context, lang string, files []File, overlay map[string][]byte) (map[string]map[int][]Location, error) {
	for {
		s, err := m.server(lang)
		if err != nil {
			return nil, err
		}
		if out, err := s.definitions(ctx, files, overlay); err != errStopped {
			return out, err
		}
	}
}

// errStopped is returned if the server was stopped on purpose before it was
// asked. A new one can answer.
var errStopped = errors.New("stopped")

func (s *server) definitions(ctx context.Context, files []File, overlay map[string][]byte) (map[string]map[int][]Location, error) {
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, fmt.Errorf("%s is still loading", s.spec.name)
	}
	if s.err != nil {
		return nil, fmt.Errorf("%s: %w", s.spec.name, s.err)
	}
	select {
	case s.batch <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("%s is busy with other questions", s.spec.name)
	}
	defer func() { <-s.batch }()
	if s.ended.Load() {
		return nil, errStopped // while we waited for the others
	}
	if s.refresh() {
		s.ended.Store(true) // so that nobody else gets it
		go s.shutdown()
		return nil, errStopped
	}
	defer s.evict()
	if err := s.show(overlay); err != nil {
		return nil, fmt.Errorf("%s: %w", s.spec.name, err)
	}

	out := map[string]map[int][]Location{}
	var mu sync.Mutex
	var failed error
	asked := false
	conv := &texts{s: s, src: maps.Clone(s.overlay)}
	for _, f := range files {
		conv.src[f.Path] = f.Src
	}
	slots := make(chan struct{}, max(1, s.spec.parallel))
	var wg sync.WaitGroup
	for _, f := range files {
		k := s.known[f.Path]
		if sum := sha256.Sum256(f.Src); k == nil || k.sum != sum {
			k = &answers{sum: sum, at: map[int][]Location{}}
			s.known[f.Path] = k
		}
		var ask []int
		for _, off := range f.Offsets {
			if locs, ok := k.at[off]; !ok {
				ask = append(ask, off)
			} else if len(locs) > 0 {
				mu.Lock()
				put(out, f.Path, off, locs)
				mu.Unlock()
			}
		}
		if len(ask) == 0 {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		asked = true
		wg.Go(func() {
			defer func() { <-slots }()
			uri, err := s.sync(f)
			if err != nil {
				return
			}
			var fg sync.WaitGroup
			for _, off := range ask {
				fg.Go(func() {
					locs, err := s.definition(ctx, uri, f.Src, off, conv)
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						failed = err
						return
					}
					k.at[off] = locs
					if len(locs) > 0 {
						put(out, f.Path, off, locs)
					}
				})
			}
			fg.Wait()
		})
	}
	wg.Wait()
	switch {
	case ctx.Err() != nil && s.conn.stalled() > stuckAfter:
		s.stop() // the next question starts a new one
		return out, fmt.Errorf("%s hung and was stopped", s.spec.name)
	case ctx.Err() != nil:
		return out, fmt.Errorf("%s did not answer everything in time", s.spec.name)
	case done(s.conn.closed):
		return out, fmt.Errorf("%s exited", s.spec.name)
	}
	var rpc *rpcError
	if failed != nil && !errors.As(failed, &rpc) { // e.g. "no package for file" is just no answer
		return out, fmt.Errorf("%s: %w", s.spec.name, failed)
	}
	if asked {
		s.fine.Store(true)
	}
	return out, nil
}

func put(m map[string]map[int][]Location, p string, off int, locs []Location) {
	if m[p] == nil {
		m[p] = map[int][]Location{}
	}
	m[p][off] = locs
}

type position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type location struct {
	URI   string `json:"uri"`
	Range struct {
		Start position `json:"start"`
	} `json:"range"`
}

func (s *server) definition(ctx context.Context, uri string, src []byte, off int, conv *texts) ([]Location, error) {
	params := map[string]any{"textDocument": map[string]any{"uri": uri}, "position": s.position(src, off)}
	var raw json.RawMessage
	for try := 0; ; try++ {
		err := s.conn.call(ctx, "textDocument/definition", params, &raw)
		var rpc *rpcError
		if errors.As(err, &rpc) && (rpc.Code == contentModified || rpc.Code == serverCancelled) && try < 20 {
			select {
			case <-time.After(100 * time.Millisecond):
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err != nil {
			return nil, err
		}
		break
	}
	if s.spec.confirm != "" && len(raw) > 2 {
		var found []json.RawMessage
		if err := s.conn.call(ctx, s.spec.confirm, params, &found); err != nil {
			return nil, err
		} else if len(found) == 0 {
			return nil, nil
		}
	}
	var locs []location
	if raw = bytes.TrimSpace(raw); len(raw) > 0 && raw[0] == '{' {
		locs = make([]location, 1)
		if err := json.Unmarshal(raw, &locs[0]); err != nil {
			return nil, err
		}
	} else if len(raw) > 0 {
		if err := json.Unmarshal(raw, &locs); err != nil {
			return nil, err
		}
	}
	var out []Location
	for _, l := range locs {
		out = append(out, conv.locate(l))
	}
	return out, nil
}

// position converts a byte offset.
func (s *server) position(src []byte, off int) position {
	off = min(off, len(src))
	start := bytes.LastIndexByte(src[:off], '\n') + 1
	p := position{Line: bytes.Count(src[:start], []byte("\n")), Character: off - start}
	if !s.utf8 {
		p.Character = 0
		for _, r := range string(src[start:off]) {
			p.Character++
			if r > 0xFFFF {
				p.Character++
			}
		}
	}
	return p
}

// offset converts a position back, or returns -1.
func (s *server) offset(src []byte, p position) int {
	at := 0
	for range p.Line {
		i := bytes.IndexByte(src[at:], '\n')
		if i < 0 {
			return -1
		}
		at += i + 1
	}
	if s.utf8 {
		return min(at+p.Character, len(src))
	}
	for n := p.Character; n > 0 && at < len(src) && src[at] != '\n'; n-- {
		r, size := utf8.DecodeRune(src[at:])
		if r > 0xFFFF {
			n--
		}
		at += size
	}
	return at
}

// texts caches the files that definitions are in.
type texts struct {
	s   *server
	mu  sync.Mutex
	src map[string][]byte
}

func (t *texts) locate(l location) Location {
	rel := t.s.m.rel(fromURI(l.URI))
	if rel == "" {
		return Location{Line: l.Range.Start.Line + 1}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	src, ok := t.src[rel]
	if !ok {
		src, _ = os.ReadFile(filepath.Join(t.s.m.opt.Root, filepath.FromSlash(rel)))
		t.src[rel] = src
	}
	out := Location{Path: rel, Line: l.Range.Start.Line + 1, Offset: t.s.offset(src, l.Range.Start)}
	if out.Offset >= 0 {
		end := out.Offset
		for end < len(src) && (src[end] == '_' || src[end] >= 0x80 || src[end]|0x20 >= 'a' && src[end]|0x20 <= 'z' || src[end] >= '0' && src[end] <= '9') {
			end++
		}
		out.Word = string(src[out.Offset:end])
	}
	return out
}

func (m *Manager) rel(p string) string {
	for _, root := range []string{m.opt.Root, m.real} {
		if r, err := filepath.Rel(root, p); err == nil && filepath.IsLocal(r) {
			return filepath.ToSlash(r)
		}
	}
	return ""
}

func toURI(p string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/...
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

func fromURI(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p := u.Path
	if runtime.GOOS == "windows" {
		p = strings.TrimPrefix(p, "/")
	}
	return filepath.FromSlash(p)
}

// ---- documents ----

func languageID(p string) string {
	switch filepath.Ext(p) {
	case ".go":
		return "go"
	case ".rs":
		return "rust"
	case ".py", ".pyi":
		return "python"
	case ".c":
		return "c"
	}
	return "cpp"
}

// sync makes sure the server sees the given content of a file.
func (s *server) sync(f File) (uri string, err error) {
	uri = toURI(filepath.Join(s.m.opt.Root, filepath.FromSlash(f.Path)))
	s.docs.Lock()
	defer s.docs.Unlock()
	s.tick++
	d := s.open[f.Path]
	switch {
	case d == nil:
		d = &doc{version: 1}
		s.open[f.Path] = d
		err = s.conn.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
			"uri": uri, "languageId": languageID(f.Path), "version": 1, "text": string(f.Src)}})
	case !bytes.Equal(d.src, f.Src):
		d.version++
		err = s.conn.notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": d.version},
			"contentChanges": []any{map[string]any{"text": string(f.Src)}}})
	}
	d.src, d.used, d.stamp = f.Src, s.tick, stamp(s.m.opt.Root, f.Path)
	return uri, err
}

// show makes the server see the overlay instead of the previous one. All its
// files stay open, as the server reads the others from disk.
func (s *server) show(overlay map[string][]byte) error {
	next := map[string][]byte{}
	for p, src := range overlay {
		if group(languageID(p)) == s.lang {
			next[p] = src
		}
	}
	if !maps.EqualFunc(s.overlay, next, bytes.Equal) {
		clear(s.known) // the definitions may be elsewhere now
	}
	s.docs.Lock()
	for p := range s.overlay {
		if _, ok := next[p]; !ok && s.open[p] != nil {
			s.close(p)
		}
	}
	s.overlay = next
	s.docs.Unlock()
	for p, src := range next {
		if _, err := s.sync(File{Path: p, Src: src}); err != nil {
			return err
		}
	}
	return nil
}

func group(id string) string {
	if id == "cpp" {
		return "c"
	}
	return id
}

func (s *server) close(p string) {
	delete(s.open, p)
	s.conn.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{
		"uri": toURI(filepath.Join(s.m.opt.Root, filepath.FromSlash(p)))}})
}

// evict closes the files that were not used for longest.
func (s *server) evict() {
	s.docs.Lock()
	defer s.docs.Unlock()
	var paths []string
	for p := range s.open {
		if _, ok := s.overlay[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Slice(paths, func(i, j int) bool { return s.open[paths[i]].used < s.open[paths[j]].used })
	for _, p := range paths[:max(0, len(paths)-maxOpen)] {
		s.close(p)
	}
}

func stamp(root, rel string) string {
	st, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return ""
	}
	return fmt.Sprint(st.ModTime().UnixNano(), " ", st.Size())
}

// refresh tells the server what changed on disk since the last batch. The
// content of open files comes from us, so it must be renewed as well. It
// reports whether the server has to be replaced: a quiescent one goes on
// answering from the old project while it loads a changed one.
func (s *server) refresh() (replace bool) {
	s.docs.Lock()
	for p, d := range s.open {
		now := stamp(s.m.opt.Root, p)
		if now == d.stamp {
			continue
		}
		s.close(p) // from now on, the server reads the file itself
		clear(s.known)
	}
	s.docs.Unlock()

	var events []any
	add := func(p string, kind int) {
		events = append(events, map[string]any{"uri": toURI(filepath.Join(s.m.opt.Root, filepath.FromSlash(p))), "type": kind})
	}
	const created, changed, deleted = 1, 2, 3
	files, outside, project := s.files, s.outside, s.project
	if s.m.opt.Files != nil {
		if gen, now := s.m.opt.Files(s.gen); now != nil {
			s.gen, s.files = gen, now
			s.scanned = time.Time{} // files may have moved in or out of the index
		}
	}
	if time.Since(s.scanned) >= rescanAfter {
		s.rescan()
		get := func(indexed, outside map[string]string, p string) (string, bool) {
			if st, ok := indexed[p]; ok {
				return st, true
			}
			st, ok := outside[p]
			return st, ok
		}
		for _, m := range []map[string]string{s.files, s.outside} {
			for p, st := range m {
				if old, ok := get(files, outside, p); !ok {
					add(p, created)
				} else if old != st {
					add(p, changed)
				}
			}
		}
		for _, m := range []map[string]string{files, outside} {
			for p := range m {
				if _, ok := get(s.files, s.outside, p); !ok {
					add(p, deleted)
				}
			}
		}
	}
	now := map[string]string{} // checked every time: there are few
	for p := range s.project {
		if st := stamp(s.m.opt.Root, p); st != "" {
			now[p] = st
		}
	}
	for _, p := range projectFiles {
		if st := stamp(s.m.opt.Root, p); st != "" {
			now[p] = st
		}
	}
	s.project = now
	if s.spec.quiescent && !maps.Equal(manifests(project), manifests(now)) {
		return true
	}
	for p, st := range now {
		if old, ok := project[p]; !ok {
			add(p, created)
		} else if old != st {
			add(p, changed)
		}
	}
	for p := range project {
		if _, ok := now[p]; !ok {
			add(p, deleted)
		}
	}
	if len(events) > 0 {
		clear(s.known)
		if s.lang == "c" {
			// clangd parses an open file again only when that file is edited, not
			// when a header or its compile command is
			s.docs.Lock()
			for p := range s.open {
				s.close(p)
			}
			s.docs.Unlock()
		}
		s.conn.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": events})
	}
	return false
}

// manifests leaves out Cargo.lock, which cargo itself writes when the server
// asks it about the project.
func manifests(project map[string]string) map[string]string {
	out := maps.Clone(project)
	maps.DeleteFunc(out, func(p, _ string) bool { return path.Base(p) != "Cargo.toml" })
	return out
}

// projectFiles decide how a server reads the sources, in any directory.
var projectFiles = []string{"go.mod", "go.sum", "go.work", "Cargo.toml", "Cargo.lock", "pyproject.toml", "pyrightconfig.json", "compile_commands.json", "compile_flags.txt", ".clangd"}

// rescan looks for the project files, and for the source files of the
// server's language that are not in the index. They can still decide what a
// name means, such as generated code listed in .gitignore.
func (s *server) rescan() {
	s.outside, s.project = map[string]string{}, map[string]string{}
	exts := extensions[s.lang]
	filepath.WalkDir(s.m.opt.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != s.m.opt.Root && (strings.HasPrefix(d.Name(), ".") || slices.Contains(foreignDirs, d.Name())) {
				return filepath.SkipDir
			}
			return nil
		}
		project := slices.Contains(projectFiles, d.Name())
		if !project && !slices.Contains(exts, strings.ToLower(filepath.Ext(p))) {
			return nil
		}
		rel := s.m.rel(p)
		if _, ok := s.files[rel]; ok || rel == "" {
			return nil
		}
		if st := stamp(s.m.opt.Root, rel); project {
			s.project[rel] = st
		} else {
			s.outside[rel] = st
		}
		return nil
	})
	s.scanned = time.Now()
}
