package query

import (
	"fmt"
	"slices"
	"testing"
)

func TestHubsCountOnlyCallsOfTheSymbol(t *testing.T) {
	e := indexed(t, repo{
		"go.mod": "module ex.org/m\n",
		"a/a.go": `package a

type Fault struct{}

func (Fault) Error() string { return "" }

func (Fault) Code() int { return 0 }

func Helper() {}

func Use(f Fault, m map[string]func() error) {
	_ = m["x"]().Error()
	_ = m["y"]().Error()
	f.Code()
	f.Code()
	f.Code()
	Helper()
	Helper()
}

func Other(m map[string]func() Fault) {
	m["x"]().Code()
}
`,
		"b/b.go": "package b\n\nfunc Helper() {}\n\nfunc Use() {\n\tHelper()\n\tHelper()\n\tHelper()\n}\n",
		"c/c.py": "def run():\n    Helper()\n    Helper()\n",
	})
	want := []string{
		"×3 a/a.go#Fault.Code (+1 on receivers of unknown type)",
		"×3 b/b.go#Helper",
		"×2 a/a.go#Helper",
	}
	if got := e.hubs(10); !slices.Equal(got, want) {
		t.Errorf("hubs:\n%q\nwant:\n%q", got, want)
	}
}

func TestRepoTypeWithManyNamesakes(t *testing.T) {
	files := repo{"z.py": "class Conn:\n    pass\n", "m.rs": "mod inner {\n    pub fn f() {}\n}\n"}
	for i := range 12 {
		files[fmt.Sprintf("a%02d.py", i)] = "def Conn():\n    pass\n"
	}
	e := indexed(t, files)
	for _, c := range []struct {
		name, lang string
		want       bool
	}{{"Conn", "python", true}, {"Conn", "rust", false}, {"inner", "rust", true}, {"inner", "cpp", false}, {"f", "rust", false}} {
		if got := e.isRepoType(c.name, c.lang); got != c.want {
			t.Errorf("isRepoType(%s, %s) = %v", c.name, c.lang, got)
		}
	}
}
