// Package patterns detects design patterns and language idioms in parsed
// symbols. Detection is heuristic (names, modifiers, signatures, bodies);
// each tag says "this looks like X", which is usually enough for an agent to
// know where to look and what conventions the codebase follows.
package patterns

import (
	"regexp"
	"slices"
	"strings"

	"github.com/astartes/astartes/internal/model"
)

// Descriptions explains each pattern tag in one line.
var Descriptions = map[string]string{
	"entry-point":          "program entry point (main / __main__)",
	"singleton":            "single shared instance accessor",
	"factory":              "function that constructs and returns objects",
	"builder":              "fluent builder (methods return self)",
	"observer":             "subscribe/notify or listener callbacks",
	"visitor":              "visit/accept double dispatch",
	"interface":            "abstract interface (pure virtual / ABC / trait / Go interface)",
	"inheritance":          "type derives from or implements other types",
	"trait-impl":           "Rust trait implementation",
	"raii":                 "resource released in destructor / Drop",
	"smart-pointers":       "unique_ptr/shared_ptr/Box/Rc/Arc ownership",
	"manual-memory":        "malloc/free or raw new/delete",
	"error-result":         "returns Result/Option or (value, error)",
	"error-propagation":    "propagates errors with ? / early returns of err",
	"exceptions":           "throws or catches exceptions",
	"goto-cleanup":         "C goto-based cleanup on error",
	"error-codes":          "C-style negative/int status return codes",
	"concurrency":          "threads, locks, channels or atomics",
	"async":                "async function / coroutine",
	"unsafe":               "Rust unsafe code",
	"generics":             "templates / generics",
	"macro-function":       "function-like macro",
	"callbacks":            "function pointers / closures / std::function passed around",
	"data-class":           "plain data type (dataclass, derive, POD struct)",
	"test":                 "test case",
	"iterator":             "iterator protocol",
	"context-manager":      "Python with-statement context manager",
	"operator-overloading": "overloads operators",
	"pimpl":                "pointer-to-implementation idiom",
	"recursion":            "calls itself",
	"decorator-definition": "Python decorator factory (returns wrapper)",
	"property":             "Python property accessor",
	"lazy-init":            "lazy / once initialisation",
	"state-machine":        "dispatches on a state variable",
	"constructor":          "constructor / new()",
	"destructor":           "destructor / drop",
}

var (
	reFactory   = regexp.MustCompile(`^(create|make|build|new|from|construct|spawn|open)([_A-Z]|$)`)
	reGoFactory = regexp.MustCompile(`^(New|Make|Create|Build|Open)[A-Z]?`)
	reSmart     = regexp.MustCompile(`\b(unique_ptr|shared_ptr|make_unique|make_shared|weak_ptr|Box::new|Rc::new|Arc::new|Rc<|Arc<|Box<)`)
	reManual    = regexp.MustCompile(`\b(malloc|calloc|realloc|free)\s*\(|\bnew\s+[A-Za-z_]|\bdelete\s*(\[\])?\s*[A-Za-z_]`)
	reConc      = regexp.MustCompile(`\b(std::thread|std::mutex|lock_guard|unique_lock|scoped_lock|std::atomic|pthread_\w+|Mutex::new|RwLock|Mutex<|AtomicU|AtomicBool|thread::spawn|tokio::spawn|mpsc::|threading\.|multiprocessing|concurrent\.futures|asyncio\.(gather|create_task|Lock)|sync\.(Mutex|RWMutex|WaitGroup|Once)|go func|chan\s+\w|<-\s*\w|\w+\s*<-)`)
	reLazy      = regexp.MustCompile(`\b(OnceCell|OnceLock|lazy_static!|Lazy<|sync\.Once|std::call_once|once_flag|functools\.(cache|lru_cache)|@cache|@lru_cache)`)
	reState     = regexp.MustCompile(`(switch\s*\(\s*\w*state\w*|match\s+\w*\.?\w*state\w*|if\s+self\.state\s*==)`)
	reCallbackC = regexp.MustCompile(`\(\s*\*\s*\w*\s*\)\s*\(|std::function<|Callable\[|impl\s+Fn|dyn\s+Fn|&dyn\s+Fn|func\(`)
	rePyOps     = regexp.MustCompile(`^__(add|sub|mul|truediv|floordiv|mod|eq|ne|lt|le|gt|ge|getitem|setitem|contains|len|call|hash|and|or|matmul|neg|iadd)__$`)
	reRustOps   = regexp.MustCompile(`^(Add|Sub|Mul|Div|Rem|Neg|Index|IndexMut|AddAssign|SubAssign|MulAssign|PartialEq|PartialOrd|Deref|DerefMut|BitAnd|BitOr|Not)$`)
	reErrCode   = regexp.MustCompile(`return\s+-\d+\s*;|return\s+-?E[A-Z]+\s*;`)
	reGoErrRet  = regexp.MustCompile(`if err != nil \{\s*return`)
)

// DetectFile tags the symbols of one file in place. symbols must belong to
// file; parent/child relations are resolved through ParentID.
func DetectFile(file *model.Node, symbols []*model.Node) {
	children := map[string][]*model.Node{}
	for _, s := range symbols {
		children[s.ParentID] = append(children[s.ParentID], s)
	}
	for _, s := range symbols {
		var tags []string
		add := func(t ...string) { tags = append(tags, t...) }
		body := s.Body
		lname := strings.ToLower(s.Name)
		sig := s.Signature
		lang := s.Lang

		if slices.Contains(s.Modifiers, "constructor") || (lang == "python" && s.Name == "__init__") {
			add("constructor")
		}
		if slices.Contains(s.Modifiers, "destructor") || (lang == "python" && s.Name == "__del__") {
			add("destructor")
		}
		if s.Kind.IsCallable() || s.Kind == model.KindDeclaration {
			// factories
			if (reFactory.MatchString(s.Name) || (lang == "go" && reGoFactory.MatchString(s.Name))) && s.Name != "new" && !slices.Contains(s.Modifiers, "constructor") {
				if returnsSomething(s) {
					add("factory")
				}
			}
			if lang == "rust" && s.Name == "new" {
				add("constructor")
			}
			if (lname == "instance" || lname == "get_instance" || lname == "getinstance" || lname == "shared" || lname == "default_instance" || lname == "global") && (slices.Contains(s.Modifiers, "static") || slices.Contains(s.Modifiers, "classmethod")) {
				add("singleton")
			}
			if strings.HasPrefix(lname, "visit") || lname == "accept" {
				add("visitor")
			}
			if containsAny(lname, "subscribe", "unsubscribe", "notify", "add_listener", "addlistener", "on_event", "add_observer", "register_handler", "add_handler", "emit") {
				add("observer")
			}
			if slices.Contains(s.Modifiers, "async") {
				add("async")
			}
			if slices.Contains(s.Modifiers, "uses-unsafe") || slices.Contains(s.Modifiers, "unsafe") {
				add("unsafe")
			}
			if slices.Contains(s.Modifiers, "operator") || rePyOps.MatchString(s.Name) {
				add("operator-overloading")
			}
			if s.Name == "__enter__" || s.Name == "__exit__" || s.Name == "__aenter__" || s.Name == "__aexit__" {
				add("context-manager")
			}
			if s.Name == "__iter__" || s.Name == "__next__" || (lang == "rust" && s.Name == "next" && strings.Contains(sig, "Option<")) {
				add("iterator")
			}
			if slices.Contains(s.Modifiers, "property") {
				add("property")
			}
			if isTest(s) {
				add("test")
			}
			if s.Kind.IsCallable() && slices.Contains(s.Calls, s.Name) && selfCall(s) {
				add("recursion")
			}
			// builder: method returning self
			if s.Kind == model.KindMethod && (strings.HasSuffix(sig, "-> Self") || strings.HasSuffix(sig, "-> &mut Self") || strings.Contains(body, "return self\n") || strings.HasSuffix(strings.TrimSpace(body), "return self") || regexp.MustCompile(`return \*this;`).MatchString(body)) && !slices.Contains(s.Modifiers, "static") && s.Name != "new" {
				add("builder")
			}
			// error handling
			switch lang {
			case "rust":
				if strings.Contains(sig, "-> Result<") || strings.Contains(sig, "-> io::Result") || strings.Contains(sig, "-> anyhow::Result") || strings.Contains(sig, "-> Option<") {
					add("error-result")
				}
				if strings.Contains(body, ")?") || strings.Contains(body, "?;") || strings.Contains(body, "?.") {
					add("error-propagation")
				}
			case "go":
				if strings.Contains(sig, "error)") || strings.HasSuffix(sig, " error") {
					add("error-result")
				}
				if reGoErrRet.MatchString(body) {
					add("error-propagation")
				}
			case "cpp":
				if strings.Contains(body, "throw ") || strings.Contains(body, "try {") || strings.Contains(body, "catch (") || strings.Contains(body, "catch(") {
					add("exceptions")
				}
				if strings.Contains(sig, "std::optional<") || strings.Contains(sig, "std::expected<") {
					add("error-result")
				}
			case "python":
				if strings.Contains(body, "raise ") || strings.Contains(body, "except ") || strings.Contains(body, "except:") {
					add("exceptions")
				}
				// decorator factory: nested def + return wrapper
				if strings.Contains(body, "functools.wraps") || strings.Contains(body, "@wraps") {
					add("decorator-definition")
				}
			case "c":
				if strings.Contains(body, "goto ") {
					add("goto-cleanup")
				}
			}
			if lang == "c" || lang == "cpp" {
				if reErrCode.MatchString(body) {
					add("error-codes")
				}
				if reManual.MatchString(body) {
					add("manual-memory")
				}
			}
			if reState.MatchString(body) {
				add("state-machine")
			}
		}
		if s.Kind == model.KindMacro && strings.Contains(sig, "(") && strings.Index(sig, "(") < strings.Index(sig+" ", " ") {
			add("macro-function")
		}
		if s.Kind == model.KindMacro && strings.HasPrefix(sig, "#define "+s.Name+"(") {
			add("macro-function")
		}

		// types
		if s.Kind.IsType() || s.Kind == model.KindImpl {
			kids := children[s.ID]
			if len(s.Bases) > 0 && s.Kind != model.KindImpl && !onlyDerives(s) {
				add("inheritance")
			}
			if s.Kind == model.KindImpl && len(s.Bases) > 0 {
				add("trait-impl")
				switch s.Bases[0] {
				case "Drop":
					add("raii")
				case "Iterator", "IntoIterator", "DoubleEndedIterator":
					add("iterator")
				case "Display", "Debug", "From", "Into", "TryFrom", "Default", "Clone":
				default:
					if reRustOps.MatchString(s.Bases[0]) {
						add("operator-overloading")
					}
				}
			}
			if s.Kind == model.KindTrait {
				add("interface")
			}
			if s.Kind == model.KindClass || s.Kind == model.KindStruct {
				if isInterface(s, kids) {
					add("interface")
				}
				for _, k := range kids {
					if slices.Contains(k.Modifiers, "destructor") && !strings.Contains(k.Signature, "= default") {
						add("raii")
					}
					if k.Name == "__enter__" {
						add("context-manager")
					}
					if k.Name == "__iter__" {
						add("iterator")
					}
					if lk := strings.ToLower(k.Name); (lk == "instance" || lk == "get_instance" || lk == "getinstance") && (slices.Contains(k.Modifiers, "static") || slices.Contains(k.Modifiers, "classmethod")) {
						add("singleton")
					}
				}
				if lang == "python" && strings.Contains(body, "_instance") && strings.Contains(body, "__new__") {
					add("singleton")
				}
				if strings.HasSuffix(s.Name, "Builder") {
					add("builder")
				}
				if containsAny(strings.ToLower(s.Name), "observer", "listener", "subscriber", "eventbus", "event_bus", "dispatcher") {
					add("observer")
				}
				if strings.HasSuffix(s.Name, "Visitor") {
					add("visitor")
				}
				if strings.HasSuffix(s.Name, "Factory") {
					add("factory")
				}
				if regexp.MustCompile(`unique_ptr<\s*(Impl|\w+Impl|Private|\w+Private)\s*>`).MatchString(s.Signature) {
					add("pimpl")
				}
			}
			if hasPrefix(s.Attrs, "@dataclass") || hasPrefix(s.Attrs, "@attr") || slices.Contains(s.Bases, "NamedTuple") || slices.Contains(s.Bases, "BaseModel") || slices.Contains(s.Bases, "TypedDict") {
				add("data-class")
			}
			if lang == "rust" && (s.Kind == model.KindStruct || s.Kind == model.KindEnum) && (slices.Contains(s.Bases, "Clone") || slices.Contains(s.Bases, "Copy")) && (slices.Contains(s.Bases, "Debug") || slices.Contains(s.Bases, "PartialEq")) {
				add("data-class")
			}
			if lang == "c" && s.Kind == model.KindStruct && len(children[s.ID]) == 0 {
				add("data-class")
			}
		}
		if slices.Contains(s.Modifiers, "template") || (lang == "rust" && regexp.MustCompile(`^(pub(\([^)]*\))?\s+)?(fn|struct|enum|trait|impl)\s*\w*\s*<`).MatchString(sig)) ||
			(lang == "go" && regexp.MustCompile(`^(func( \([^)]*\))? \w+|type \w+)\[`).MatchString(sig)) ||
			(lang == "python" && (strings.Contains(sig, "Generic[") || strings.Contains(sig, "[T]"))) {
			add("generics")
		}
		if s.Kind != model.KindNamespace && s.Kind != model.KindImpl {
			// For types, the body includes methods; scan only callables and fields.
			scan := body
			if s.Kind.IsType() {
				scan = s.Signature
			}
			if reSmart.MatchString(scan) {
				add("smart-pointers")
			}
			if reConc.MatchString(scan) {
				add("concurrency")
			}
			if reLazy.MatchString(scan) || hasPrefix(s.Attrs, "@functools.cache") || hasPrefix(s.Attrs, "@cache") || hasPrefix(s.Attrs, "@lru_cache") || hasPrefix(s.Attrs, "@functools.lru_cache") || hasPrefix(s.Attrs, "@cached_property") {
				add("lazy-init")
			}
			if s.Kind == model.KindTypedef && reCallbackC.MatchString(sig) {
				add("callbacks")
			} else if (s.Kind.IsCallable() || s.Kind == model.KindDeclaration) && reCallbackC.MatchString(paramsOf(sig)) {
				add("callbacks")
			}
		}
		s.Patterns = model.Dedupe(append(s.Patterns, tags...))
	}
	file.Patterns = model.Dedupe(file.Patterns)
}

func isTest(s *model.Node) bool {
	if hasPrefix(s.Attrs, "#[test]") || hasPrefix(s.Attrs, "#[tokio::test") || hasPrefix(s.Attrs, "#[rstest") {
		return true
	}
	switch s.Lang {
	case "python":
		return strings.HasPrefix(s.Name, "test_") || strings.HasPrefix(s.Name, "test") && strings.Contains(s.Path, "test")
	case "go":
		return strings.HasSuffix(s.Path, "_test.go") && (strings.HasPrefix(s.Name, "Test") || strings.HasPrefix(s.Name, "Benchmark") || strings.HasPrefix(s.Name, "Fuzz"))
	case "c", "cpp":
		switch s.Name {
		case "TEST", "TEST_F", "TEST_P", "TEST_CASE", "SCENARIO", "BOOST_AUTO_TEST_CASE":
			return true
		}
		return strings.HasPrefix(s.Name, "test_") && strings.Contains(s.Path, "test")
	}
	return false
}

func isInterface(s *model.Node, kids []*model.Node) bool {
	if s.Lang == "python" {
		if slices.Contains(s.Bases, "ABC") || slices.Contains(s.Bases, "ABCMeta") || slices.Contains(s.Bases, "Protocol") {
			return true
		}
		for _, k := range kids {
			if slices.Contains(k.Modifiers, "abstract") {
				return true
			}
		}
		return false
	}
	pure, methods := 0, 0
	for _, k := range kids {
		if k.Kind == model.KindMethod || k.Kind == model.KindDeclaration {
			if slices.Contains(k.Modifiers, "destructor") || slices.Contains(k.Modifiers, "constructor") {
				continue
			}
			methods++
			if slices.Contains(k.Modifiers, "pure-virtual") {
				pure++
			}
		}
	}
	return pure > 0 && pure*2 >= methods
}

func onlyDerives(s *model.Node) bool {
	if s.Lang != "rust" {
		return false
	}
	for _, a := range s.Attrs {
		if strings.HasPrefix(a, "#[derive(") {
			return true
		}
	}
	return false
}

func returnsSomething(s *model.Node) bool {
	sig := s.Signature
	switch s.Lang {
	case "python":
		return !strings.Contains(sig, "-> None") && (strings.Contains(sig, "->") || strings.Contains(s.Body, "return "))
	case "rust":
		return strings.Contains(sig, "->")
	case "go":
		i := strings.LastIndex(sig, ")")
		return i >= 0 && strings.TrimSpace(sig[i+1:]) != "" || strings.Count(sig, "(") >= 2
	default:
		return !strings.HasPrefix(sig, "void ") && !strings.Contains(sig, " void ")
	}
}

// paramsOf returns the parameter list part of a signature.
func paramsOf(sig string) string {
	i := strings.Index(sig, "(")
	if i < 0 {
		return ""
	}
	return sig[i:]
}

func hasPrefix(l []string, p string) bool {
	for _, x := range l {
		if strings.HasPrefix(x, p) {
			return true
		}
	}
	return false
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// selfCall checks that a call to the node's own name is direct (plain call,
// or via self/this/Self) rather than a same-named method on another object.
func selfCall(s *model.Node) bool {
	body := s.Body
	// skip the definition line itself
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	}
	name := regexp.QuoteMeta(s.Name)
	var re *regexp.Regexp
	if s.Kind == model.KindMethod {
		re = regexp.MustCompile(`(\bself\.|\bthis->|\bSelf::|\bthis\.|^|[^.\w>:])` + name + `\s*\(`)
		if s.Lang == "python" {
			re = regexp.MustCompile(`\b(self|cls)\.` + name + `\s*\(`)
		}
	} else {
		re = regexp.MustCompile(`(^|[^.\w>:])` + name + `\s*\(`)
	}
	return re.MatchString(body)
}
