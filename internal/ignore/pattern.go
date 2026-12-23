package ignore

import "strings"

// pattern is one line of an ignore file, with the meaning gitignore(5) gives it.
type pattern struct {
	negate   bool
	dirOnly  bool
	anchored bool     // contains a slash, so it matches from the file's own folder
	segments []string // split on "/"; "**" stands for any number of folders
}

// parse reads the lines of an ignore file.
func parse(text string) []pattern {
	var out []pattern
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if p, ok := parseLine(line); ok {
			out = append(out, p)
		}
	}
	return out
}

func parseLine(line string) (p pattern, ok bool) {
	// Trailing spaces do not count unless a backslash protects them.
	for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, `\ `) {
		line = line[:len(line)-1]
	}
	if line == "" || line[0] == '#' {
		return p, false
	}
	if line[0] == '!' {
		p.negate = true
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		p.dirOnly = true
		line = line[:len(line)-1]
	}
	if strings.HasPrefix(line, "/") {
		p.anchored = true
		line = line[1:]
	}
	if line == "" {
		return p, false
	}
	p.segments = strings.Split(line, "/")
	if len(p.segments) > 1 {
		p.anchored = true
	}
	return p, true
}

// match tests a path given as components relative to the ignore file's folder.
func (p *pattern) match(path []string, isDir bool) bool {
	if p.dirOnly && !isDir {
		return false
	}
	if !p.anchored {
		return glob(p.segments[0], path[len(path)-1])
	}
	return matchSegments(p.segments, path)
}

func matchSegments(pat, path []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return len(path) > 0 // "dir/**" matches everything inside dir
			}
			for i := 0; i <= len(path); i++ {
				if matchSegments(pat[1:], path[i:]) {
					return true
				}
			}
			return false
		}
		if len(path) == 0 || !glob(pat[0], path[0]) {
			return false
		}
		pat, path = pat[1:], path[1:]
	}
	return len(path) == 0
}

// glob matches one path component against a pattern with *, ?, [...] and \.
func glob(pat, name string) bool {
	star, mark := -1, 0
	p, n := 0, 0
	for n < len(name) {
		if p < len(pat) {
			if pat[p] == '*' {
				star, mark = p, n
				p++
				continue
			}
			if next, ok := matchOne(pat, p, name[n]); ok {
				p = next
				n++
				continue
			}
		}
		if star < 0 {
			return false
		}
		mark++
		p, n = star+1, mark
	}
	for p < len(pat) && pat[p] == '*' {
		p++
	}
	return p == len(pat)
}

// matchOne matches the single-character pattern at pat[p] against c and returns
// where the pattern continues.
func matchOne(pat string, p int, c byte) (next int, ok bool) {
	switch pat[p] {
	case '?':
		return p + 1, true
	case '\\':
		if p+1 < len(pat) {
			return p + 2, pat[p+1] == c
		}
		return p + 1, false // a trailing backslash never matches
	case '[':
		return matchClass(pat, p, c)
	}
	return p + 1, pat[p] == c
}

func matchClass(pat string, p int, c byte) (next int, ok bool) {
	i := p + 1
	negate := false
	if i < len(pat) && (pat[i] == '!' || pat[i] == '^') {
		negate = true
		i++
	}
	found := false
	for first := true; ; first = false {
		if i >= len(pat) {
			return len(pat), false // never closed
		}
		if pat[i] == ']' && !first {
			i++
			break
		}
		if strings.HasPrefix(pat[i:], "[:") {
			if end := strings.Index(pat[i:], ":]"); end > 0 {
				in, known := inNamedClass(pat[i+2:i+end], c)
				if !known {
					return len(pat), false
				}
				found = found || in
				i += end + 2
				continue
			}
		}
		lo := pat[i]
		if lo == '\\' && i+1 < len(pat) {
			i++
			lo = pat[i]
		}
		i++
		hi := lo
		if i+1 < len(pat) && pat[i] == '-' && pat[i+1] != ']' {
			i++
			hi = pat[i]
			if hi == '\\' && i+1 < len(pat) {
				i++
				hi = pat[i]
			}
			i++
		}
		if lo <= c && c <= hi {
			found = true
		}
	}
	return i, found != negate
}

func inNamedClass(name string, c byte) (in, known bool) {
	lower := c >= 'a' && c <= 'z'
	upper := c >= 'A' && c <= 'Z'
	digit := c >= '0' && c <= '9'
	graph := c > ' ' && c < 0x7f
	switch name {
	case "alnum":
		return lower || upper || digit, true
	case "alpha":
		return lower || upper, true
	case "blank":
		return c == ' ' || c == '\t', true
	case "cntrl":
		return c < ' ' || c == 0x7f, true
	case "digit":
		return digit, true
	case "graph":
		return graph, true
	case "lower":
		return lower, true
	case "print":
		return graph || c == ' ', true
	case "punct":
		return graph && !(lower || upper || digit), true
	case "space":
		return c == ' ' || c >= '\t' && c <= '\r', true
	case "upper":
		return upper, true
	case "xdigit":
		return digit || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F', true
	}
	return false, false
}
