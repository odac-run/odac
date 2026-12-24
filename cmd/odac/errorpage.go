package main

import (
	"encoding/json"
	"fmt"

	"odac/internal/apiproto"
	"odac/internal/proxy/errorpage"
)

// errorPageCommand is `odac domain error-page`: a domain's own HTML for the answers ODAC
// gives in place of the app.
func errorPageCommand() *command {
	return &command{
		sub: []entry{
			{"set", &command{
				description: "Show your own HTML file when the app cannot answer or a visitor is refused. Styles, images and fonts must be inside the file",
				args:        []string{"-d", "--domain", "-f", "--file"},
				action:      (*app).errorPageSet,
			}},
			{"show", &command{
				description: "Print a domain's own error page",
				args:        []string{"-d", "--domain"},
				action:      (*app).errorPageShow,
			}},
			{"reset", &command{
				description: "Go back to the default error page",
				args:        []string{"-d", "--domain"},
				action: func(a *app, args []string) int {
					return a.callMessage("domain.errorpage.reset", []any{mtlsDomainArg(a, args)})
				},
			}},
		},
	}
}

// errorPageSet checks the file here as well: JSON hides from the server that a file is
// not UTF-8, and a huge one would only end in a closed connection.
func (a *app) errorPageSet(args []string) int {
	domain := mtlsDomainArg(a, args)
	file := parseArg(args, "-f", "--file")
	if file == "" {
		file = a.question(__("Enter the HTML file: "))
	}
	html, err := errorpage.ReadFile(file)
	if err != nil {
		fmt.Fprintln(a.errOut, __("Failed to read %s: %s", file, __(err.Error())))
		return 1
	}
	return a.callMessage("domain.errorpage.set", []any{domain, html})
}

func (a *app) errorPageShow(args []string) int {
	domain := mtlsDomainArg(a, args)
	if !a.check() {
		fmt.Fprintln(a.errOut, "Odac server is not running.")
		return 1
	}
	auth, _ := a.cfg.Map("api")["auth"].(string)
	resp, err := a.client.Call(apiproto.Request{Auth: auth, Action: "domain.errorpage.show", Data: []any{domain}}, nil)
	if err != nil {
		fmt.Fprintln(a.errOut, "Socket error:", err)
		return 1
	}
	var page struct {
		HTML string `json:"html"`
	}
	if resp.Result && json.Unmarshal(resp.Data, &page) == nil && page.HTML != "" {
		fmt.Fprintln(a.out, page.HTML)
		return 0
	}
	(&renderer{out: a.out, errOut: a.errOut, messageOnly: true}).final(resp)
	if !resp.Result {
		return 1
	}
	return 0
}
