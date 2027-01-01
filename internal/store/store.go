// Package store persists the code tree in a local SQLite database (pure Go,
// no external service) and keeps an in-memory vector index for fast
// similarity search.
//
// Tables:
//
//	files     path -> content hash, mtime, size (incremental indexing)
//	nodes     every tree node (repo, dirs, files, symbols)
//	calls     caller node -> callee name        (call graph)
//	bases     node -> base/trait name           (type hierarchy)
//	imports   file -> include/import target     (dependency graph)
//	patterns  node -> detected pattern          (pattern lookup)
//	refs      file -> identifier occurrences    (references, unused code)
//	todos     file -> TODO/FIXME comments
//	vectors   node -> embedding                 (semantic search)
//	fts       FTS5 index over identifier-split terms (BM25 search)
package store

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	_ "modernc.org/sqlite"

	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT);
CREATE TABLE IF NOT EXISTS files(path TEXT PRIMARY KEY, hash TEXT, mtime INTEGER, size INTEGER, lang TEXT);
CREATE TABLE IF NOT EXISTS nodes(
	id TEXT PRIMARY KEY, parent_id TEXT, ord INTEGER, kind TEXT, name TEXT, qual_name TEXT, lang TEXT,
	path TEXT, start_line INTEGER, end_line INTEGER, signature TEXT, doc TEXT, summary TEXT,
	complexity INTEGER, hash TEXT, data TEXT);
CREATE INDEX IF NOT EXISTS nodes_parent ON nodes(parent_id, ord);
CREATE INDEX IF NOT EXISTS nodes_path ON nodes(path);
CREATE INDEX IF NOT EXISTS nodes_name ON nodes(name COLLATE NOCASE);
CREATE INDEX IF NOT EXISTS nodes_kind ON nodes(kind);
CREATE TABLE IF NOT EXISTS calls(src TEXT, callee TEXT, qual TEXT);
CREATE INDEX IF NOT EXISTS calls_src ON calls(src);
CREATE INDEX IF NOT EXISTS calls_callee ON calls(callee);
CREATE TABLE IF NOT EXISTS bases(node_id TEXT, child TEXT, base TEXT);
CREATE INDEX IF NOT EXISTS bases_node ON bases(node_id);
CREATE INDEX IF NOT EXISTS bases_base ON bases(base);
CREATE INDEX IF NOT EXISTS bases_child ON bases(child);
CREATE TABLE IF NOT EXISTS imports(path TEXT, target TEXT);
CREATE INDEX IF NOT EXISTS imports_path ON imports(path);
CREATE INDEX IF NOT EXISTS imports_target ON imports(target);
CREATE TABLE IF NOT EXISTS patterns(node_id TEXT, pattern TEXT);
CREATE INDEX IF NOT EXISTS patterns_node ON patterns(node_id);
CREATE INDEX IF NOT EXISTS patterns_pattern ON patterns(pattern);
CREATE TABLE IF NOT EXISTS callsites(src TEXT, path TEXT, line INTEGER, pos INTEGER, callee TEXT, qual TEXT, nargs INTEGER, recv INTEGER);
CREATE INDEX IF NOT EXISTS callsites_callee ON callsites(callee);
CREATE INDEX IF NOT EXISTS callsites_path ON callsites(path);
CREATE TABLE IF NOT EXISTS refs(path TEXT, name TEXT, count INTEGER, lines TEXT);
CREATE INDEX IF NOT EXISTS refs_name ON refs(name);
CREATE INDEX IF NOT EXISTS refs_path ON refs(path);
CREATE TABLE IF NOT EXISTS todos(path TEXT, line INTEGER, text TEXT);
CREATE INDEX IF NOT EXISTS todos_path ON todos(path);
CREATE TABLE IF NOT EXISTS vectors(node_id TEXT PRIMARY KEY, vec BLOB);
CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(id UNINDEXED, terms, tokenize='unicode61');
`

// Store is the persistent index.
type Store struct {
	db  *sql.DB
	mu  sync.RWMutex // guards vecs/meta
	vec map[string]vecEntry
	dim int
}

type vecEntry struct {
	v    []float32
	kind model.Kind
	path string
	lang string
}

// Open opens (or creates) the database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(OFF)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: one writer; reads are fast enough serialised
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	s := &Store{db: db, vec: map[string]vecEntry{}}
	if err := s.loadVectors(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// CopyTo writes a copy of the database to a new file.
func (s *Store) CopyTo(path string) error {
	_, err := s.db.Exec(`VACUUM INTO ?`, path)
	return err
}

// Meta returns a meta value.
func (s *Store) Meta(key string) string {
	var v string
	_ = s.db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	return v
}

// SetMeta sets a meta value.
func (s *Store) SetMeta(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// Reset deletes all indexed data (used when the embedder or schema changes).
func (s *Store) Reset() error {
	s.mu.Lock()
	s.vec = map[string]vecEntry{}
	s.mu.Unlock()
	// drop and recreate so schema changes take effect
	for _, t := range []string{"files", "nodes", "calls", "bases", "imports", "patterns", "refs", "todos", "callsites", "vectors", "fts"} {
		if _, err := s.db.Exec("DROP TABLE IF EXISTS " + t); err != nil {
			return err
		}
	}
	_, err := s.db.Exec(schema)
	return err
}

// FileState is the stored state of a source file.
type FileState struct {
	Hash  string
	Mtime int64
	Size  int64
}

// Files returns the stored state for every indexed file.
func (s *Store) Files() (map[string]FileState, error) {
	rows, err := s.db.Query(`SELECT path, hash, mtime, size FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]FileState{}
	for rows.Next() {
		var p string
		var st FileState
		if err := rows.Scan(&p, &st.Hash, &st.Mtime, &st.Size); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

// TouchFile updates mtime/size without reindexing (content unchanged).
func (s *Store) TouchFile(path string, st FileState) error {
	_, err := s.db.Exec(`UPDATE files SET mtime=?, size=? WHERE path=?`, st.Mtime, st.Size, path)
	return err
}

// FileUpdate is one file to (re)write.
type FileUpdate struct {
	State   FileState
	File    *model.Node
	Symbols []*model.Node
	Vectors map[string][]float32
	Terms   map[string]string // node id -> FTS terms
	Refs    map[string]RefInfo
	Todos   []TodoInfo
	Sites   []SiteInfo
}

// SiteInfo is one call expression.
type SiteInfo struct {
	Src, Call   string
	Line, NArgs int
	Pos         int // byte offset of the argument list, -1 if there is none
	Recv        bool
}

// RefInfo counts identifier occurrences in one file.
type RefInfo struct {
	Count int
	Lines []int
}

// TodoInfo is a marker comment.
type TodoInfo struct {
	Line int
	Text string
}

// ReplaceFiles atomically replaces the nodes of the given files.
func (s *Store) ReplaceFiles(ups []FileUpdate) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var removed []string
	for _, u := range ups {
		ids, err := deleteFileTx(tx, u.File.Path)
		if err != nil {
			return err
		}
		removed = append(removed, ids...)
		if _, err := tx.Exec(`INSERT OR REPLACE INTO files(path,hash,mtime,size,lang) VALUES(?,?,?,?,?)`,
			u.File.Path, u.State.Hash, u.State.Mtime, u.State.Size, u.File.Lang); err != nil {
			return err
		}
		all := append([]*model.Node{u.File}, u.Symbols...)
		for i, n := range all {
			if err := insertNodeTx(tx, n, i, u.Vectors[n.ID], u.Terms[n.ID]); err != nil {
				return err
			}
		}
		for name, r := range u.Refs {
			if _, err := tx.Exec(`INSERT INTO refs(path,name,count,lines) VALUES(?,?,?,?)`, u.File.Path, name, r.Count, joinInts(r.Lines)); err != nil {
				return err
			}
		}
		for _, c := range u.Sites {
			qual, name := parser.SplitCall(c.Call)
			if _, err := tx.Exec(`INSERT INTO callsites(src,path,line,pos,callee,qual,nargs,recv) VALUES(?,?,?,?,?,?,?,?)`,
				c.Src, u.File.Path, c.Line, c.Pos, name, qual, c.NArgs, c.Recv); err != nil {
				return err
			}
		}
		for _, t := range u.Todos {
			if _, err := tx.Exec(`INSERT INTO todos(path,line,text) VALUES(?,?,?)`, u.File.Path, t.Line, t.Text); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	for _, id := range removed {
		delete(s.vec, id)
	}
	for _, u := range ups {
		all := append([]*model.Node{u.File}, u.Symbols...)
		for _, n := range all {
			if v := u.Vectors[n.ID]; v != nil {
				s.vec[n.ID] = vecEntry{v: v, kind: n.Kind, path: n.Path, lang: n.Lang}
				s.dim = len(v)
			}
		}
	}
	s.mu.Unlock()
	return nil
}

// DeleteFiles removes files and their nodes.
func (s *Store) DeleteFiles(paths []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var removed []string
	for _, p := range paths {
		ids, err := deleteFileTx(tx, p)
		if err != nil {
			return err
		}
		removed = append(removed, ids...)
		if _, err := tx.Exec(`DELETE FROM files WHERE path=?`, p); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	for _, id := range removed {
		delete(s.vec, id)
	}
	s.mu.Unlock()
	return nil
}

// ReplaceTree replaces the repo/dir nodes, or only the given ones if only is
// not nil.
func (s *Store) ReplaceTree(nodes []*model.Node, vecs map[string][]float32, terms map[string]string, only map[string]bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM nodes WHERE kind IN ('repo','dir')`)
	if err != nil {
		return err
	}
	var old []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		if only == nil || only[id] {
			old = append(old, id)
		}
	}
	rows.Close()
	for _, id := range old {
		if err := deleteNodeTx(tx, id); err != nil {
			return err
		}
	}
	for i, n := range nodes {
		if only != nil && !only[n.ID] {
			continue
		}
		if err := insertNodeTx(tx, n, i, vecs[n.ID], terms[n.ID]); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	for _, id := range old {
		delete(s.vec, id)
	}
	for _, n := range nodes {
		if v := vecs[n.ID]; v != nil {
			s.vec[n.ID] = vecEntry{v: v, kind: n.Kind, path: n.Path}
		}
	}
	s.mu.Unlock()
	return nil
}

func deleteFileTx(tx *sql.Tx, path string) ([]string, error) {
	rows, err := tx.Query(`SELECT id FROM nodes WHERE path=? AND kind NOT IN ('repo','dir')`, path)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if err := deleteNodeTx(tx, id); err != nil {
			return nil, err
		}
	}
	for _, q := range []string{`DELETE FROM imports WHERE path=?`, `DELETE FROM refs WHERE path=?`, `DELETE FROM todos WHERE path=?`, `DELETE FROM callsites WHERE path=?`} {
		if _, err := tx.Exec(q, path); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// deleteFTS removes the text of a node. An fts5 table can only be searched by
// rowid (or text) without reading all of it, so its rows share the rowid of
// their node.
const deleteFTS = `DELETE FROM fts WHERE rowid=(SELECT rowid FROM nodes WHERE id=?)`

func deleteNodeTx(tx *sql.Tx, id string) error {
	for _, q := range []string{
		deleteFTS, // needs the node
		`DELETE FROM nodes WHERE id=?`, `DELETE FROM calls WHERE src=?`, `DELETE FROM bases WHERE node_id=?`,
		`DELETE FROM patterns WHERE node_id=?`, `DELETE FROM vectors WHERE node_id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return nil
}

type nodeData struct {
	Modifiers []string `json:"m,omitempty"`
	Attrs     []string `json:"a,omitempty"`
	Bases     []string `json:"b,omitempty"`
	Calls     []string `json:"c,omitempty"`
	Imports   []string `json:"i,omitempty"`
	Patterns  []string `json:"p,omitempty"`
}

func insertNodeTx(tx *sql.Tx, n *model.Node, ord int, vec []float32, terms string) error {
	data, _ := json.Marshal(nodeData{n.Modifiers, n.Attrs, n.Bases, n.Calls, n.Imports, n.Patterns})
	if _, err := tx.Exec(deleteFTS, n.ID); err != nil { // of a node that is replaced below
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO nodes(id,parent_id,ord,kind,name,qual_name,lang,path,start_line,end_line,signature,doc,summary,complexity,hash,data)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n.ID, n.ParentID, ord, string(n.Kind), n.Name, n.QualName, n.Lang, n.Path, n.StartLine, n.EndLine,
		n.Signature, n.Doc, n.Summary, n.Complex, n.Hash, string(data)); err != nil {
		return err
	}
	for _, c := range n.Calls {
		qual, name := parser.SplitCall(c)
		if _, err := tx.Exec(`INSERT INTO calls(src,callee,qual) VALUES(?,?,?)`, n.ID, name, qual); err != nil {
			return err
		}
	}
	child := n.Name
	if n.Kind == model.KindImpl {
		child = ImplType(n.Name)
	}
	for _, b := range n.Bases {
		if _, err := tx.Exec(`INSERT INTO bases(node_id,child,base) VALUES(?,?,?)`, n.ID, child, b); err != nil {
			return err
		}
	}
	if n.Kind == model.KindFile {
		for _, imp := range n.Imports {
			if _, err := tx.Exec(`INSERT INTO imports(path,target) VALUES(?,?)`, n.Path, imp); err != nil {
				return err
			}
		}
	}
	for _, p := range n.Patterns {
		if _, err := tx.Exec(`INSERT INTO patterns(node_id,pattern) VALUES(?,?)`, n.ID, p); err != nil {
			return err
		}
	}
	if vec != nil {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO vectors(node_id,vec) VALUES(?,?)`, n.ID, encodeVec(vec)); err != nil {
			return err
		}
	}
	if terms != "" {
		if _, err := tx.Exec(`INSERT INTO fts(rowid,id,terms) SELECT rowid,id,? FROM nodes WHERE id=?`, terms, n.ID); err != nil {
			return err
		}
	}
	return nil
}

// ImplType extracts the implementing type from a Rust impl node name
// ("impl Trait for Type" or "impl Type").
func ImplType(name string) string {
	if i := strings.LastIndex(name, " for "); i >= 0 {
		return name[i+5:]
	}
	return strings.TrimPrefix(name, "impl ")
}

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func (s *Store) loadVectors() error {
	rows, err := s.db.Query(`SELECT v.node_id, v.vec, n.kind, n.path, n.lang FROM vectors v JOIN nodes n ON n.id=v.node_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind, path string
		var lang sql.NullString
		var blob []byte
		if err := rows.Scan(&id, &blob, &kind, &path, &lang); err != nil {
			return err
		}
		v := decodeVec(blob)
		s.vec[id] = vecEntry{v: v, kind: model.Kind(kind), path: path, lang: lang.String}
		s.dim = len(v)
	}
	return rows.Err()
}

// ---- queries ----

const nodeCols = `id,parent_id,kind,name,qual_name,lang,path,start_line,end_line,signature,doc,summary,complexity,hash,data`

func scanNode(sc interface{ Scan(...any) error }) (*model.Node, error) {
	var n model.Node
	var kind, data string
	var parent, lang sql.NullString
	if err := sc.Scan(&n.ID, &parent, &kind, &n.Name, &n.QualName, &lang, &n.Path, &n.StartLine, &n.EndLine,
		&n.Signature, &n.Doc, &n.Summary, &n.Complex, &n.Hash, &data); err != nil {
		return nil, err
	}
	n.ParentID, n.Lang, n.Kind = parent.String, lang.String, model.Kind(kind)
	var d nodeData
	_ = json.Unmarshal([]byte(data), &d)
	n.Modifiers, n.Attrs, n.Bases, n.Calls, n.Imports, n.Patterns = d.Modifiers, d.Attrs, d.Bases, d.Calls, d.Imports, d.Patterns
	return &n, nil
}

func (s *Store) queryNodes(q string, args ...any) ([]*model.Node, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Get returns a node by id (nil if missing).
func (s *Store) Get(id string) (*model.Node, error) {
	ns, err := s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE id=?`, id)
	if err != nil || len(ns) == 0 {
		return nil, err
	}
	return ns[0], nil
}

// GetMany returns nodes by id, in no particular order.
func (s *Store) GetMany(ids []string) (map[string]*model.Node, error) {
	out := map[string]*model.Node{}
	for start := 0; start < len(ids); start += 400 {
		end := min(start+400, len(ids))
		chunk := ids[start:end]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ns, err := s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			out[n.ID] = n
		}
	}
	return out, nil
}

// Children returns the direct children of a node in source order.
func (s *Store) Children(id string) ([]*model.Node, error) {
	return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE parent_id=? ORDER BY ord, start_line, name`, id)
}

// FileNodes returns all nodes of a file (file node first), in source order.
func (s *Store) FileNodes(path string) ([]*model.Node, error) {
	return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE path=? AND kind NOT IN ('repo','dir') ORDER BY ord`, path)
}

// AllOfKinds returns all nodes of the given kinds.
func (s *Store) AllOfKinds(kinds ...model.Kind) ([]*model.Node, error) {
	ph := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
	args := make([]any, len(kinds))
	for i, k := range kinds {
		args[i] = string(k)
	}
	return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE kind IN (`+ph+`) ORDER BY path, ord`, args...)
}

// FindByName finds symbols by exact name or qualified-name suffix
// (case-insensitive). With fuzzy, substring matches are included.
func (s *Store) FindByName(name string, fuzzy bool, limit int) ([]*model.Node, error) {
	name = strings.TrimSpace(name)
	if fuzzy {
		like := "%" + escapeLike(name) + "%"
		return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE kind NOT IN ('repo','dir','file') AND (name LIKE ? ESCAPE '\' OR qual_name LIKE ? ESCAPE '\')
			ORDER BY (lower(name)=lower(?)) DESC, length(name), path LIMIT ?`, like, like, name, limit)
	}
	return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE kind NOT IN ('repo','dir','file') AND (name=? COLLATE NOCASE OR qual_name=? COLLATE NOCASE
		OR qual_name LIKE ? ESCAPE '\' OR qual_name LIKE ? ESCAPE '\') ORDER BY path, ord LIMIT ?`,
		name, name, "%::"+escapeLike(name), "%."+escapeLike(name), limit)
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func prefixCols(p string) string {
	cols := strings.Split(nodeCols, ",")
	for i, c := range cols {
		cols[i] = p + "." + c
	}
	return strings.Join(cols, ",")
}

// NameCount is a name with an occurrence count.
type NameCount struct {
	Name  string
	Count int
}

// Derived returns nodes that list base as a base class / trait.
func (s *Store) Derived(base string) ([]*model.Node, error) {
	return s.queryNodes(`SELECT `+prefixCols("n")+` FROM nodes n JOIN bases b ON b.node_id=n.id WHERE b.base=? ORDER BY n.path, n.ord`, base)
}

// BasesOf returns base names declared for a type name (across classes and
// Rust impl blocks).
func (s *Store) BasesOf(typeName string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT base FROM bases WHERE child=?`, typeName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var b string
		rows.Scan(&b)
		out = append(out, b)
	}
	return out, rows.Err()
}

// ImplsOf returns Rust impl blocks / Go methods' containers for a type.
func (s *Store) ImplsOf(typeName string) ([]*model.Node, error) {
	return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE kind='impl' AND (name=? OR name LIKE ?) ORDER BY path, ord`,
		"impl "+typeName, "% for "+escapeLike(typeName))
}

// ImportedBy returns files whose imports match one of the targets exactly
// or end with "/target".
func (s *Store) ImportedBy(targets []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, t := range targets {
		rows, err := s.db.Query(`SELECT DISTINCT path FROM imports WHERE target=? OR target LIKE ? ESCAPE '\'`, t, "%/"+escapeLike(t))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p string
			rows.Scan(&p)
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		rows.Close()
	}
	sort.Strings(out)
	return out, nil
}

// PatternCount is a pattern with its occurrence count.
type PatternCount = NameCount

// PatternCounts counts patterns, optionally under a path prefix.
func (s *Store) PatternCounts(prefix string) ([]PatternCount, error) {
	rows, err := s.db.Query(`SELECT p.pattern, COUNT(*) c FROM patterns p JOIN nodes n ON n.id=p.node_id
		WHERE n.path LIKE ? ESCAPE '\' GROUP BY p.pattern ORDER BY c DESC`, escapeLike(prefix)+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PatternCount
	for rows.Next() {
		var pc PatternCount
		rows.Scan(&pc.Name, &pc.Count)
		out = append(out, pc)
	}
	return out, rows.Err()
}

// NodesWithPattern returns nodes tagged with a pattern under a prefix.
func (s *Store) NodesWithPattern(pattern, prefix string, limit int) ([]*model.Node, error) {
	return s.queryNodes(`SELECT `+prefixCols("n")+` FROM nodes n JOIN patterns p ON p.node_id=n.id
		WHERE p.pattern=? AND n.path LIKE ? ESCAPE '\' ORDER BY n.path, n.ord LIMIT ?`, pattern, escapeLike(prefix)+"%", limit)
}

// Stats summarises the index.
type Stats struct {
	Files   int
	Nodes   int
	ByKind  map[string]int
	ByLang  map[string]int
	Vectors int
}

// Stats returns index statistics.
func (s *Store) Stats() (Stats, error) {
	st := Stats{ByKind: map[string]int{}, ByLang: map[string]int{}}
	s.db.QueryRow(`SELECT COUNT(*) FROM files`).Scan(&st.Files)
	s.db.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&st.Nodes)
	rows, err := s.db.Query(`SELECT kind, COUNT(*) FROM nodes GROUP BY kind`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var k string
		var c int
		rows.Scan(&k, &c)
		st.ByKind[k] = c
	}
	rows.Close()
	rows, err = s.db.Query(`SELECT lang, COUNT(*) FROM files GROUP BY lang`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var k string
		var c int
		rows.Scan(&k, &c)
		st.ByLang[k] = c
	}
	rows.Close()
	s.mu.RLock()
	st.Vectors = len(s.vec)
	s.mu.RUnlock()
	return st, nil
}

// ---- search ----

// Filter restricts search results.
type Filter struct {
	Kinds  []model.Kind
	Prefix string // path prefix
	Lang   string
}

func (f Filter) match(kind model.Kind, path, lang string) bool {
	if f.Prefix != "" && !strings.HasPrefix(path, f.Prefix) {
		return false
	}
	if f.Lang != "" && lang != f.Lang {
		return false
	}
	if len(f.Kinds) > 0 {
		for _, k := range f.Kinds {
			if k == kind {
				return true
			}
		}
		return false
	}
	return true
}

// Hit is a scored search result id.
type Hit struct {
	ID    string
	Score float64
}

// VectorSearch returns the k nearest nodes to q by cosine similarity.
func (s *Store) VectorSearch(q []float32, f Filter, k int) []Hit {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hits := make([]Hit, 0, 256)
	for id, e := range s.vec {
		if !f.match(e.kind, e.path, e.lang) {
			continue
		}
		hits = append(hits, Hit{id, float64(embed.Cosine(q, e.v))})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// TextSearch runs a BM25 full-text query over the identifier-split terms.
func (s *Store) TextSearch(terms []string, f Filter, k int) ([]Hit, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	var qs []string
	for _, t := range terms {
		qs = append(qs, `"`+strings.ReplaceAll(t, `"`, ``)+`"`)
	}
	rows, err := s.db.Query(`SELECT f.id, bm25(fts) AS r, n.kind, n.path, n.lang FROM fts f JOIN nodes n ON n.id=f.id
		WHERE fts MATCH ? ORDER BY r LIMIT ?`, strings.Join(qs, " OR "), k*4)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var id, kind, path string
		var lang sql.NullString
		var r float64
		if err := rows.Scan(&id, &r, &kind, &path, &lang); err != nil {
			return nil, err
		}
		if !f.match(model.Kind(kind), path, lang.String) {
			continue
		}
		hits = append(hits, Hit{id, -r})
		if len(hits) >= k {
			break
		}
	}
	return hits, rows.Err()
}

// SymbolsByNames returns symbols (functions, methods, declarations, macros,
// types) whose short name is one of names.
func (s *Store) SymbolsByNames(names []string) ([]*model.Node, error) {
	var out []*model.Node
	for start := 0; start < len(names); start += 400 {
		chunk := names[start:min(start+400, len(names))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, n := range chunk {
			args[i] = n
		}
		ns, err := s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE kind NOT IN ('repo','dir','file','namespace','impl') AND name IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, ns...)
	}
	return out, nil
}

// FilePaths returns all indexed file paths.
func (s *Store) FilePaths() ([]string, error) {
	rows, err := s.db.Query(`SELECT path FROM files ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		rows.Scan(&p)
		out = append(out, p)
	}
	return out, rows.Err()
}

func joinInts(l []int) string {
	var b strings.Builder
	for i, x := range l {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(fmt.Sprint(x))
	}
	return b.String()
}

func splitInts(s string) []int {
	var out []int
	for _, p := range strings.Split(s, ",") {
		var x int
		if _, err := fmt.Sscan(p, &x); err == nil {
			out = append(out, x)
		}
	}
	return out
}

// RefSite is where an identifier occurs.
type RefSite struct {
	Path  string
	Count int
	Lines []int
}

// References returns the files and lines where name occurs.
func (s *Store) References(name string) ([]RefSite, error) {
	rows, err := s.db.Query(`SELECT path, count, lines FROM refs WHERE name=? ORDER BY path`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefSite
	for rows.Next() {
		var r RefSite
		var lines string
		rows.Scan(&r.Path, &r.Count, &lines)
		r.Lines = splitInts(lines)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RefTotals returns the total occurrence count per language and
// identifier, keyed "lang\x00name".
func (s *Store) RefTotals() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT f.lang, r.name, SUM(r.count) FROM refs r JOIN files f ON f.path=r.path GROUP BY f.lang, r.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var l, n string
		var c int
		rows.Scan(&l, &n, &c)
		out[l+"\x00"+n] = c
	}
	return out, rows.Err()
}

// Todos returns marker comments under a path prefix.
func (s *Store) Todos(prefix string, limit int) ([]RefSite, []TodoInfo, error) {
	rows, err := s.db.Query(`SELECT path, line, text FROM todos WHERE path LIKE ? ESCAPE '\' ORDER BY path, line LIMIT ?`, escapeLike(prefix)+"%", limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var paths []RefSite
	var todos []TodoInfo
	for rows.Next() {
		var p string
		var t TodoInfo
		rows.Scan(&p, &t.Line, &t.Text)
		paths = append(paths, RefSite{Path: p})
		todos = append(todos, t)
	}
	return paths, todos, rows.Err()
}

// AllSymbols returns every symbol node (no repo/dir/file).
func (s *Store) AllSymbols(prefix string) ([]*model.Node, error) {
	return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE kind NOT IN ('repo','dir','file') AND path LIKE ? ESCAPE '\' ORDER BY path, ord`, escapeLike(prefix)+"%")
}

// AllFiles returns all file nodes.
func (s *Store) AllFiles() ([]*model.Node, error) { return s.AllOfKinds(model.KindFile) }

// CallSite is one recorded call.
type CallSite struct {
	Src, Path, Callee, Qual string
	Recv                    bool // called through a receiver (obj.m())
}

// CallSites returns the calls to any of the given short names.
func (s *Store) CallSites(names []string) ([]CallSite, error) {
	var out []CallSite
	for start := 0; start < len(names); start += 400 {
		chunk := names[start:min(start+400, len(names))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, n := range chunk {
			args[i] = n
		}
		rows, err := s.db.Query(`SELECT DISTINCT src, path, callee, COALESCE(qual,''), recv FROM callsites WHERE callee IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c CallSite
			rows.Scan(&c.Src, &c.Path, &c.Callee, &c.Qual, &c.Recv)
			out = append(out, c)
		}
		rows.Close()
	}
	return out, nil
}

// CallCount is a form of call with its number of call sites in one file.
type CallCount struct {
	CallSite // without Src
	Lang     string
	Count    int
}

// CallCounts counts the call sites of the limit most called names that a
// function, method or macro of the index has.
func (s *Store) CallCounts(limit int) ([]CallCount, error) {
	rows, err := s.db.Query(`SELECT c.callee, COALESCE(c.qual,''), c.recv, c.path, f.lang, COUNT(*)
		FROM callsites c JOIN nodes f ON f.id='file:'||c.path
		WHERE c.callee IN (SELECT callee FROM callsites
			WHERE callee IN (SELECT name FROM nodes WHERE kind IN ('function','method','macro'))
			GROUP BY callee ORDER BY COUNT(*) DESC, callee LIMIT ?)
		GROUP BY 1, 2, 3, 4`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallCount
	for rows.Next() {
		var c CallCount
		if err := rows.Scan(&c.Callee, &c.Qual, &c.Recv, &c.Path, &c.Lang, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GoMethods returns Go methods with the given receiver type declared in a
// directory (Go methods may live in any file of the package).
func (s *Store) GoMethods(typeName, dir string) ([]*model.Node, error) {
	like := escapeLike(dir) + "/%"
	if dir == "." || dir == "" {
		like = "%"
	}
	return s.queryNodes(`SELECT `+nodeCols+` FROM nodes WHERE lang='go' AND kind='method' AND qual_name LIKE ? ESCAPE '\' AND path LIKE ? ESCAPE '\' ORDER BY path, ord`,
		escapeLike(typeName)+".%", like)
}

// Site is a stored call expression.
type Site struct {
	Src, Path, Callee, Qual string
	Line, NArgs             int
	Pos                     int // byte offset of the argument list, -1 if there is none
	Recv                    bool
}

func (s *Store) sites(where string, args ...any) ([]Site, error) {
	rows, err := s.db.Query(`SELECT src, path, line, pos, callee, COALESCE(qual,''), nargs, recv FROM callsites WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Site
	for rows.Next() {
		var c Site
		rows.Scan(&c.Src, &c.Path, &c.Line, &c.Pos, &c.Callee, &c.Qual, &c.NArgs, &c.Recv)
		out = append(out, c)
	}
	return out, rows.Err()
}

// SitesIn returns the call sites in files under a path prefix.
func (s *Store) SitesIn(prefix string) ([]Site, error) {
	return s.sites(`path LIKE ? ESCAPE '\' ORDER BY path, line`, escapeLike(prefix)+"%")
}

// SitesCalling returns call sites whose callee short name is name.
func (s *Store) SitesCalling(name string) ([]Site, error) {
	return s.sites(`callee=? ORDER BY path, line`, name)
}
