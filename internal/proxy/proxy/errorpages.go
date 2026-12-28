package proxy

import (
	"log"
	"net"
	"net/http"
	"os"
	"strings"

	"odac/internal/netutil"
	"odac/internal/proxy/config"
	"odac/internal/proxy/errorpage"
)

// customPage is a domain's own error page as it was read, with the file it came from.
type customPage struct {
	file     os.FileInfo
	template *errorpage.Template
}

// loadErrorPages reads the pages domains name, keyed by path. A page whose file did not
// change since prev is kept, because every config push comes through here. One that cannot
// be read is left out, so its domain gets the default page, and the next push tries again.
func loadErrorPages(domains map[string]config.Website, prev map[string]customPage) map[string]customPage {
	pages := make(map[string]customPage)
	for name, site := range domains {
		if site.ErrorPage == "" {
			continue
		}
		file, err := os.Lstat(site.ErrorPage)
		if err == nil {
			if old, ok := prev[site.ErrorPage]; ok && sameFile(old.file, file) {
				pages[site.ErrorPage] = old
				continue
			}
			var src string
			if src, err = errorpage.ReadStored(site.ErrorPage); err == nil {
				pages[site.ErrorPage] = customPage{file: file, template: errorpage.Parse(src)}
				continue
			}
		}
		log.Printf("Error page of %s cannot be used, sending the default one: %v", logSafe(name), err)
	}
	return pages
}

func sameFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// writeError answers a request to site with the site's own page, or the default one.
// host is normalized as ServeHTTP normalizes it.
func (p *Proxy) writeError(w http.ResponseWriter, r *http.Request, host string, site config.Website, kind errorpage.Kind, opts errorpage.Options) {
	if site.ErrorPage != "" {
		if pages := p.errorPages.Load(); pages != nil {
			opts.Page = (*pages)[site.ErrorPage].template
		}
	}
	if opts.Page != nil {
		// Any label below a record routes to it, so the client may have made this one up.
		if opts.Domain = host; !netutil.IsHostname(host) {
			opts.Domain = site.Domain
		}
	}
	errorpage.Write(w, r, kind, opts)
}

// WriteError answers a request ODAC refuses before it is routed, as the firewall does,
// with the page of the domain it names. A host that a client certificate policy hides gets
// the default page, since the domain's own one would tell that the record exists.
func (p *Proxy) WriteError(w http.ResponseWriter, r *http.Request, kind errorpage.Kind, opts errorpage.Options) {
	host := requestHost(r)
	var site config.Website
	if errorpage.AcceptsHTML(r) {
		p.mu.RLock()
		site, _ = p.resolveDomain(host)
		p.mu.RUnlock()
		if t := p.clientAuth.Load(); t != nil {
			if rec := t.records[site.Domain]; rec != nil && !rec.allows(host) {
				site = config.Website{}
			}
		}
	}
	p.writeError(w, r, host, site, kind, opts)
}

// requestHost is the Host a request is routed by: lower case, without port and "www.".
func requestHost(r *http.Request) string {
	host := strings.ToLower(r.Host)
	if strings.Contains(host, ":") {
		host, _, _ = net.SplitHostPort(host)
	}
	return strings.TrimPrefix(host, "www.")
}
