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
		"The application behind this site is not running right now. Please try again in a moment.", true},
	Timeout: {http.StatusGatewayTimeout, "This site is taking too long to respond",
		"The application did not answer in time. Please try again in a moment.", true},
	BadGateway: {http.StatusBadGateway, "Something went wrong on this site",
		"The application did not send a valid response. Please try again in a moment.", true},
	UnknownDomain: {http.StatusNotFound, "There is no site at this address",
		"This domain points to this server, but no application is connected to it.", false},
	Blocked: {http.StatusForbidden, "Access denied",
		"Your request was blocked by this site's security rules.", false},
	CertificateRequired: {http.StatusForbidden, "A client certificate is required",
		"This site only accepts visitors with a valid client certificate installed on their device.", false},
	RateLimited: {http.StatusTooManyRequests, "Too many requests",
		"You have sent too many requests in a short time. Please wait a moment and try again.", true},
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

// compiled is the default page of one kind. Without a request ID the page is the same
// for everyone, so a blocked or rate limited flood costs no rendering.
type compiled struct {
	withID *Template
	static string
}

var defaults = compileDefaults()

func compileDefaults() (out [kinds]compiled) {
	for k := range out {
		d := definitions[k]
		src := section(defaultHTML, "retry", d.retry)
		v := d.values("")
		out[k].withID = Parse(section(src, "id", true))
		out[k].static = Parse(section(src, "id", false)).Render(v)
	}
	return out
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

func (d definition) values(requestID string) Values {
	return Values{Message: d.message, RequestID: requestID, Status: strconv.Itoa(d.status), Title: d.title}
}

// Options carries what one answer adds to its kind.
type Options struct {
	// RequestID is shown to the visitor so a report can be matched with the log.
	RequestID string
	// RetryAfter is sent as Retry-After. Zero takes the kind's default.
	RetryAfter time.Duration
}

// Write answers r with the page or the text of kind. Headers already on w stay, so the
// caller sets the ones that describe the connection first.
func Write(w http.ResponseWriter, r *http.Request, kind Kind, opts Options) {
	d := definitions[kind]
	page := AcceptsHTML(r)

	body, contentType := d.title+"\n", "text/plain; charset=utf-8"
	if page {
		contentType = "text/html; charset=utf-8"
		if id := safeRequestID(opts.RequestID); id != "" {
			body = defaults[kind].withID.Render(d.values(id))
		} else {
			body = defaults[kind].static
		}
	}

	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Content-Type", contentType)
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Server", "ODAC")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Add("Vary", "Accept")
	if page {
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
		_, _ = io.WriteString(w, body)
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
