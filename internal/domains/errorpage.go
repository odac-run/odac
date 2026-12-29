package domains

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"odac/internal/api"
	"odac/internal/proxy/errorpage"
)

// A record with its own error page carries errorPage: true and the HTML lies beside the
// config, at errorpage.Path. The proxy reads the file itself; the record only tells it to.

// SetErrorPage makes html the page visitors of a domain and its subdomains get when ODAC
// answers in place of the app.
func (d *Domain) SetErrorPage(domainArg, htmlArg any) api.Result {
	html, _ := htmlArg.(string)
	if err := errorpage.Check(html); err != nil {
		return api.Res(false, __("This error page cannot be used: %s.", __(err.Error())))
	}

	d.pages.Lock()
	domain, _, errMsg := d.errorPageRecord(domainArg)
	if errMsg != "" {
		d.pages.Unlock()
		return api.Res(false, errMsg)
	}
	if err := writeSecret(errorpage.Path(d.cfg.BaseDir(), domain), []byte(html)); err != nil {
		d.pages.Unlock()
		d.log.Error("Failed to save the error page of %s: %s", domain, err.Error())
		return api.Res(false, __("The error page of %s could not be saved: %s", domain, err.Error()))
	}
	d.markErrorPage(domain, true)
	d.pages.Unlock()

	d.log.Log("Domain %s has its own error page", domain)
	if d.proxy != nil {
		d.proxy.SyncConfig()
	}
	return api.Res(true, __("%s now uses your error page.", domain))
}

// ShowErrorPage returns a domain's own page as {domain, html}, or no data when it uses the
// default one.
func (d *Domain) ShowErrorPage(domainArg any) api.Result {
	d.pages.Lock()
	defer d.pages.Unlock()
	domain, custom, errMsg := d.errorPageRecord(domainArg)
	if errMsg != "" {
		return api.Res(false, errMsg)
	}
	if !custom {
		return api.Res(true, __("%s uses the default error page.", domain))
	}
	html, err := errorpage.ReadStored(errorpage.Path(d.cfg.BaseDir(), domain))
	if err != nil {
		return api.Res(false, __("The error page of %s cannot be read, so visitors get the default one: %s", domain, err.Error()))
	}
	return api.Res(true, __("%s uses its own error page.", domain), map[string]any{"domain": domain, "html": html})
}

// ResetErrorPage returns a domain to the default page.
func (d *Domain) ResetErrorPage(domainArg any) api.Result {
	d.pages.Lock()
	domain, custom, errMsg := d.errorPageRecord(domainArg)
	if errMsg != "" {
		d.pages.Unlock()
		return api.Res(false, errMsg)
	}
	if custom {
		d.markErrorPage(domain, false)
		d.removeErrorPage(domain)
	}
	d.pages.Unlock()

	if custom {
		d.log.Log("Domain %s is back on the default error page", domain)
		if d.proxy != nil {
			d.proxy.SyncConfig()
		}
	}
	return api.Res(true, __("%s uses the default error page.", domain))
}

// errorPageRecord finds the record an error page belongs to and whether it has one, or a
// message for the user. A subdomain has no page of its own, so it is sent to its parent.
func (d *Domain) errorPageRecord(domainArg any) (domain string, custom bool, errMsg string) {
	domain, errMsg = d.validateStored(domainArg)
	if errMsg != "" {
		return "", false, errMsg
	}
	d.cfg.View(func() {
		domains := d.domainsLocked(false)
		if record, _ := domains[domain].(map[string]any); record != nil {
			custom = record["errorPage"] == true
			return
		}
		for _, parent := range keysByLengthDesc(domains) {
			record, _ := domains[parent].(map[string]any)
			if record != nil && strings.HasSuffix(domain, "."+parent) &&
				listContains(record["subdomain"], strings.TrimSuffix(domain, "."+parent)) {
				errMsg = __("%s is a subdomain and uses the error page of %s.", domain, parent)
				return
			}
		}
		errMsg = __("Domain %s not found.", domain)
	})
	return domain, custom, errMsg
}

func (d *Domain) markErrorPage(domain string, custom bool) {
	d.cfg.Mutate(func() {
		record, _ := d.domainsLocked(false)[domain].(map[string]any)
		if record == nil {
			return
		}
		if custom {
			record["errorPage"] = true
		} else {
			delete(record, "errorPage")
		}
		d.cfg.Touch("domains")
	})
}

// removeErrorPage deletes a domain's file. Without the mark on the record a file that
// stays behind is never shown, so a failure is only logged.
func (d *Domain) removeErrorPage(domain string) {
	if err := os.Remove(errorpage.Path(d.cfg.BaseDir(), domain)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		d.log.Error("Failed to delete the error page of %s: %s", domain, err.Error())
	}
}
