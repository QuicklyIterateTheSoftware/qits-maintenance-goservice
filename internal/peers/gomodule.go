package peers

import (
	"path"
	"strings"
)

// Go module paths as the GOPROXY protocol and this service's guards want them: hand
// ports of the retired Java LatestResolver.escapeModule / staysUnderBase and
// GoModulePath.problem / printable (qits-3115, qits-4321). A module name comes from a
// go.mod, which a repository controls, and it becomes part of a request path, so it
// is checked before anything is asked.

// maxPrinted is how many characters of a name Printable keeps before it cuts.
const maxPrinted = 200

// EscapeModulePath spells a module path as the GOPROXY protocol does: every upper-case
// letter becomes '!' and its lower-case form, since a proxy may sit on a
// case-insensitive file system (github.com/BurntSushi/toml → github.com/!burnt!sushi/toml).
func EscapeModulePath(module string) string {
	var b strings.Builder
	b.Grow(len(module) + 4)
	for i := 0; i < len(module); i++ {
		c := module[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Printable makes a name from a repository safe for a log line or an error column:
// every character outside printable ASCII (control characters, CR, LF, ESC, anything
// non-ASCII) becomes '?', and a name longer than 200 characters is cut and ends in "...".
func Printable(name string) string {
	runes := []rune(name)
	cut := len(runes) > maxPrinted
	if cut {
		runes = runes[:maxPrinted]
	}
	var b strings.Builder
	b.Grow(len(runes) + 3)
	for _, r := range runes {
		if r >= 0x20 && r <= 0x7e {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	if cut {
		b.WriteString("...")
	}
	return b.String()
}

// ModulePathProblem says why p is not a valid Go module path, or "" when it is (Go's
// own rules, golang.org/x/mod/module CheckPath, as far as they matter here):
//   - only A-Z a-z 0-9 . - _ ~ and the slash between elements;
//   - no leading or trailing slash, and no empty, "." or ".." element;
//   - no element starts or ends with a dot;
//   - the first element holds a dot, is lower case, and does not start with a dash.
func ModulePathProblem(p string) string {
	if p == "" {
		return "the path is empty"
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return "the path starts or ends with a slash"
	}
	elements := strings.Split(p, "/")
	for _, el := range elements {
		if el == "" {
			return "the path has an empty element"
		}
		if el == "." || el == ".." {
			return "the path has a '" + Printable(el) + "' element"
		}
		if strings.HasPrefix(el, ".") || strings.HasSuffix(el, ".") {
			return "the element '" + Printable(el) + "' starts or ends with a dot"
		}
		for i := 0; i < len(el); i++ {
			c := el[i]
			allowed := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
				c == '.' || c == '-' || c == '_' || c == '~'
			if !allowed {
				return "the path holds a character Go does not allow in a module path"
			}
		}
	}
	first := elements[0]
	if !strings.Contains(first, ".") {
		return "the first element '" + Printable(first) + "' holds no dot"
	}
	if strings.HasPrefix(first, "-") {
		return "the first element starts with a dash"
	}
	for i := 0; i < len(first); i++ {
		c := first[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
			return "the first element may hold only lower-case letters, digits, dots and dashes"
		}
	}
	return ""
}

// StaysUnderBase reports whether a request path appended to a base stays under that
// base: it starts with '/', and holds no '.' or '..' segment, no empty segment, no
// query, no fragment, no percent escape, no backslash and nothing outside printable
// ASCII. A second guard behind ModulePathProblem.
func StaysUnderBase(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c <= 0x20 || c >= 0x7f || c == '?' || c == '#' || c == '%' || c == '\\' {
			return false
		}
	}
	return path.Clean("/root"+p) == "/root"+p
}
