// Package errorpage answers the requests ODAC itself has to refuse or cannot deliver:
// the app is down, it does not answer, no app is registered for the name, or a rule
// blocked the visitor. An app's own error responses never come here.
//
// A browser navigation gets an HTML page and every other client a short text, so API
// callers, assets and WebSocket handshakes are not answered with a document. The pages
// are self-contained: they are shown exactly when nothing else on the site may load.
package errorpage

import (
	_ "embed"
	"encoding/base64"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Kind is one reason ODAC answers in place of the app.
type Kind int

const (
	// Unavailable: no connection to the app could be made, so it is stopped or starting.
	Unavailable Kind = iota
	// Timeout: the app accepted the request and did not answer in time.
	Timeout
	// BadGateway: the app broke the connection or answered with something invalid.
	BadGateway
	// UnknownDomain: the name points at this server but belongs to no app.
	UnknownDomain
	// Blocked: a firewall rule refuses the visitor.
	Blocked
	// CertificateRequired: the host needs a client certificate the visitor did not prove.
	CertificateRequired
	// RateLimited: the visitor sent too many requests.
	RateLimited

	kinds
)

type definition struct {
	status  int
	title   string
	message string
	retry   bool // trying again can help, so the page offers it
}

var definitions = [kinds]definition{
	Unavailable: {http.StatusServiceUnavailable, "This site is temporarily unavailable",
		"The app behind this site isn't running right now. Please try again in a moment.", true},
	Timeout: {http.StatusGatewayTimeout, "This site is taking too long to respond",
		"The app behind this site didn't answer in time. Please try again in a moment.", true},
	BadGateway: {http.StatusBadGateway, "Something went wrong on this site",
		"The app behind this site didn't send a complete response. Please try again in a moment.", true},
	UnknownDomain: {http.StatusNotFound, "There is no site at this address",
		"This domain points to this server, but no app is connected to it. If it's yours, add it to an app in ODAC.", false},
	Blocked: {http.StatusForbidden, "Access denied",
		"This site's security rules blocked your request.", false},
	CertificateRequired: {http.StatusForbidden, "This site needs a client certificate",
		"You can only open it from a device with a valid certificate installed.", false},
	RateLimited: {http.StatusTooManyRequests, "Too many requests",
		"You've sent too many requests in a short time. Please wait a moment, then try again.", true},
}

// unavailableRetry is how long clients are asked to wait for an app that is down. It is
// short because a restart or a deploy is the usual reason.
const unavailableRetry = 10 * time.Second

const maxRequestIDLen = 64

// contentPolicy lets a page use its own inline styles and images and nothing else.
const contentPolicy = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'self'"

//go:embed default.html
var defaultHTML string

// titleFont is DM Sans Bold (font/OFL.txt) cut down to what the status and the titles
// use: letters, digits, space and '.,- . The rest of the page takes the system font,
// because embedding the text weight too doubled the page for little visible gain.
//
//go:embed font/dm-sans-700.woff2
var titleFont []byte

// compiled is the default page of one kind. A page with nothing of the request on it is
// the same for everyone, so a blocked or rate limited flood costs no rendering.
type compiled struct {
	static string
	// variants is indexed by whether the page names the domain and the request ID.
	variants [2][2]*Template
}

var defaults = compileDefaults()

func compileDefaults() (out [kinds]compiled) {
	page := strings.Replace(defaultHTML, "<!--font-->", base64.StdEncoding.EncodeToString(titleFont), 1)
	for k := range out {
		d := definitions[k]
		src := section(page, "retry", d.retry)
		for domain := range 2 {
			for id := range 2 {
				out[k].variants[domain][id] = Parse(section(section(src, "domain", domain == 1), "id", id == 1))
			}
		}
		out[k].static = out[k].variants[0][0].Render(d.values("", ""))
	}
	return out
}

// page renders the default page of kind for one request.
func page(kind Kind, domain, requestID string) []string {
	if domain == "" && requestID == "" {
		return []string{defaults[kind].static}
	}
	return defaults[kind].variants[present(domain)][present(requestID)].pieces(definitions[kind].values(domain, requestID))
}

func present(s string) int {
	if s == "" {
		return 0
	}
	return 1
}

// section keeps or drops the part of src between <!--name--> and <!--/name-->, and
// always drops the markers.
func section(src, name string, keep bool) string {
	before, rest, _ := strings.Cut(src, "<!--"+name+"-->")
	inner, after, _ := strings.Cut(rest, "<!--/"+name+"-->")
	if !keep {
		inner = ""
	}
	return before + inner + after
}

func (d definition) values(domain, requestID string) Values {
	return Values{Domain: domain, Message: d.message, RequestID: requestID, Status: strconv.Itoa(d.status), Title: d.title}
}

// Options carries what one answer adds to its kind.
type Options struct {
	// Domain is shown on the page. Only a checked hostname belongs here, since the
	// client picks its Host header.
	Domain string
	// Page is the domain's own page, used instead of the default one. Nil takes the
	// default.
	Page *Template
	// RequestID is shown to the visitor so a report can be matched with the log.
	RequestID string
	// RetryAfter is sent as Retry-After. Zero takes the kind's default.
	RetryAfter time.Duration
}

// Write answers r with the page or the text of kind. Headers already on w stay, so the
// caller sets the ones that describe the connection first.
func Write(w http.ResponseWriter, r *http.Request, kind Kind, opts Options) {
	d := definitions[kind]
	wantsPage := AcceptsHTML(r)

	body, contentType := []string{d.title, "\n"}, "text/plain; charset=utf-8"
	if wantsPage {
		contentType = "text/html; charset=utf-8"
		if id := safeRequestID(opts.RequestID); opts.Page != nil {
			body = opts.Page.pieces(d.values(opts.Domain, id))
		} else {
			body = page(kind, opts.Domain, id)
		}
	}
	size := 0
	for _, s := range body {
		size += len(s)
	}

	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(size))
	h.Set("Content-Type", contentType)
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Server", "ODAC")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Add("Vary", "Accept")
	if wantsPage {
		h.Set("Content-Security-Policy", contentPolicy)
	}
	retry := opts.RetryAfter
	if retry == 0 && kind == Unavailable {
		retry = unavailableRetry
	}
	if retry > 0 {
		h.Set("Retry-After", strconv.FormatInt(int64((retry+time.Second-1)/time.Second), 10))
	}

	w.WriteHeader(d.status)
	if r.Method != http.MethodHead {
		for _, s := range body {
			if _, err := io.WriteString(w, s); err != nil {
				return // the client is gone
			}
		}
	}
}

// AcceptsHTML reports a request that names text/html in Accept, as every browser
// navigation does. A bare */* is what scripts, assets and command line clients send.
func AcceptsHTML(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" {
		return false
	}
	for _, field := range r.Header["Accept"] {
		for item := range strings.SplitSeq(field, ",") {
			mediaType, params, _ := strings.Cut(item, ";")
			if strings.EqualFold(strings.TrimSpace(mediaType), "text/html") && !refused(params) {
				return true
			}
		}
	}
	return false
}

// refused reports a weight of zero, which means "not acceptable".
func refused(params string) bool {
	for param := range strings.SplitSeq(params, ";") {
		name, value, _ := strings.Cut(param, "=")
		if strings.EqualFold(strings.TrimSpace(name), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			return err == nil && q == 0
		}
	}
	return false
}

// safeRequestID drops an ID a client made up to put its own text on the page.
func safeRequestID(id string) string {
	if len(id) > maxRequestIDLen {
		return ""
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return ""
		}
	}
	return id
}
