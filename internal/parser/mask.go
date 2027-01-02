package parser

import "regexp"

// Macros in places where the C grammar has no room for them make tree-sitter
// misread the declaration around them: "class LEVELDB_EXPORT Status {" is no
// class and "void Add() LOCKS_EXCLUDED(mu_)" declares LOCKS_EXCLUDED. They are
// blanked before parsing; all offsets stay valid.
var declMacros = []*regexp.Regexp{
	regexp.MustCompile(`\b(?:class|struct|union)\s+([A-Z][A-Z0-9_]{2,}(?:\([^()\n]*\))?)\s+[A-Za-z_][\w:]*\s*(?:final\s*)?[:{]`),
	regexp.MustCompile(`(?m)^[ \t]*([A-Z][A-Z0-9_]*_(?:EXPORT|EXTERN|API|PUBLIC|DECL|IMPORT|INLINE|UNUSED))\s+[A-Za-z_]`),
	regexp.MustCompile(`[\w)\]]\s+((?:ABSL_)?(?:(?:PT_)?GUARDED_BY|LOCKS_EXCLUDED|(?:EXCLUSIVE|SHARED)_(?:LOCKS_REQUIRED|LOCK_FUNCTION|TRYLOCK_FUNCTION)|UNLOCK_FUNCTION|REQUIRES(?:_SHARED)?|EXCLUDES|ACQUIRED_(?:AFTER|BEFORE)|LOCK_RETURNED)\([^()\n]*\))`),
	// enumerators and declarations: NAME LIB_DEPRECATED(8.3.0, "use X") = 3,
	regexp.MustCompile(`[\w)]\s+([A-Z][A-Z0-9_]*DEPRECATED\([^()\n]*\))\s*[=,;}]`),
}

// maskMacros returns the source to parse and the blanked ranges.
func maskMacros(lang Lang, src []byte) ([]byte, [][2]int) {
	if lang != LangC && lang != LangCPP {
		return src, nil
	}
	var ranges [][2]int
	for _, re := range declMacros {
		for _, m := range re.FindAllSubmatchIndex(src, -1) {
			ranges = append(ranges, [2]int{m[2], m[3]})
		}
	}
	if len(ranges) == 0 {
		return src, nil
	}
	out := append([]byte(nil), src...)
	for _, r := range ranges {
		for i := r[0]; i < r[1]; i++ {
			out[i] = ' '
		}
	}
	return out, ranges
}
