package errorpage

import (
	"html"
	"strings"
)

// Values fills a template's placeholders. Every value is escaped for HTML when it is
// rendered, because the domain and the request ID come from the client.
type Values struct {
	Domain    string
	Message   string
	RequestID string
	Status    string
	Title     string
}

// Template is an HTML document split at its placeholders once, so rendering it for a
// request only joins strings. It is immutable and safe for concurrent use.
type Template struct {
	parts []part
}

type part struct {
	text string
	key  string // placeholder name; "" for literal text
}

// maxPlaceholder bounds a placeholder with its opening braces and spaces.
const maxPlaceholder = 64

// Parse splits src at {{domain}}, {{message}}, {{request_id}}, {{status}} and
// {{title}}, with optional spaces inside the braces. Any other braces stay as they are, so inline CSS
// and scripts need no escaping. It is linear in src, which can be 256 KB of braces.
func Parse(src string) *Template {
	t := &Template{}
	literal, from, end := 0, 0, 0
	for {
		open := strings.Index(src[from:], "{{")
		if open < 0 {
			break
		}
		open += from
		if end < open+2 { // else the last one found is still the next
			next := strings.Index(src[open+2:], "}}")
			if next < 0 {
				break
			}
			end = open + 2 + next
		}
		key := ""
		if end-open <= maxPlaceholder {
			key = strings.TrimSpace(src[open+2 : end])
		}
		switch key {
		case "domain", "message", "request_id", "status", "title":
		default:
			from = open + 1
			continue
		}
		t.parts = append(t.parts, part{text: src[literal:open]}, part{key: key})
		literal, from = end+2, end+2
	}
	t.parts = append(t.parts, part{text: src[literal:]})
	return t
}

// Render returns the document with v in place of the placeholders.
func (t *Template) Render(v Values) string {
	return strings.Join(t.pieces(v), "")
}

// pieces returns the rendered document in parts that share the template's own text, so
// answering a flood of refused requests does not copy a large page for each of them.
func (t *Template) pieces(v Values) []string {
	out := make([]string, len(t.parts))
	for i, p := range t.parts {
		switch p.key {
		case "":
			out[i] = p.text
		case "domain":
			out[i] = html.EscapeString(v.Domain)
		case "message":
			out[i] = html.EscapeString(v.Message)
		case "request_id":
			out[i] = html.EscapeString(v.RequestID)
		case "status":
			out[i] = html.EscapeString(v.Status)
		case "title":
			out[i] = html.EscapeString(v.Title)
		}
	}
	return out
}
