// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package traffic

import "strings"

const (
	// Other stands for paths that are not shown: not starting with /, too long or unreadable,
	// and for pages beyond the most that are kept apart.
	Other = "(other)"
	// None stands for a line without a path.
	None = "(none)"

	maxPage     = 120
	maxSegments = 8
)

var staticEndings = map[string]bool{"png": true, "jpg": true, "jpeg": true, "gif": true, "svg": true, "webp": true,
	"avif": true, "ico": true, "css": true, "js": true, "mjs": true, "map": true, "woff": true, "woff2": true,
	"ttf": true, "eot": true}

// barePath is the path alone: no query, fragment or session suffix (they can hold tokens),
// no scheme and host.
func barePath(p string) string {
	p = cutHost(p)
	if i := strings.IndexAny(p, "?#;"); i >= 0 {
		p = p[:i]
	}
	if p == "" {
		return None
	}
	if p[0] != '/' {
		return Other
	}
	for i := range len(p) {
		if p[i] < 0x20 || p[i] == 0x7f {
			return Other
		}
	}
	return p
}

// cutHost removes a leading scheme and host: http://shop.example.com/x is /x.
func cutHost(p string) string {
	i := 0
	for i < len(p) && (p[i] >= 'a' && p[i] <= 'z' || p[i] >= 'A' && p[i] <= 'Z') {
		i++
	}
	if i == 0 || !strings.HasPrefix(p[i:], "://") {
		return p
	}
	rest := p[i+3:]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		return rest[j:]
	}
	return "/"
}

// Page is the page a path belongs to: numbers, IDs and tokens become *, and so do the file
// names of images and styles. Nothing in it names one person or one record.
func Page(path string) string {
	if !strings.HasPrefix(path, "/") {
		return path
	}
	var b strings.Builder
	rest, more := path[1:], true
	for n := 1; more; n++ {
		b.WriteByte('/')
		if n > maxSegments {
			b.WriteByte('*')
			break
		}
		var seg string
		seg, rest, more = strings.Cut(rest, "/")
		if hidden(seg) || !more && isStatic(seg) {
			seg = "*"
		}
		b.WriteString(seg)
	}
	if b.Len() > maxPage {
		return Other
	}
	return b.String()
}

func isStatic(seg string) bool {
	i := strings.LastIndexByte(seg, '.')
	if i < 0 || len(seg)-i > 6 {
		return false
	}
	end := []byte(seg[i+1:])
	for j, c := range end {
		if c >= 'A' && c <= 'Z' {
			end[j] = c + 'a' - 'A'
		}
	}
	return staticEndings[string(end)]
}

// hidden reports whether a part of a path names one record or holds a token, not a page.
func hidden(seg string) bool {
	var digitsSeen, marks int
	hex := true
	for i := range len(seg) {
		switch c := seg[i]; {
		case digit(c):
			digitsSeen++
		case c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		case c == '-':
			marks++
		case c == '_' || c == '.':
			marks++
			hex = false
		case c == '@':
			return true
		default:
			hex = false
		}
	}
	switch n := len(seg); {
	case strings.Contains(seg, "%40"):
		return true
	case digitsSeen == 0:
		return false
	case digitsSeen == n, n >= 8 && hex, n >= 32:
		return true
	default:
		return n >= 16 && marks == 0
	}
}
