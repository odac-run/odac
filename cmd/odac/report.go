package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	"odac/internal/apiproto"
	"odac/internal/report/service"
)

// reportCommand is `odac report`: the owner's consent to error reports and what they hold.
func reportCommand() *command {
	set := func(on bool) func(a *app, args []string) int {
		return func(a *app, _ []string) int {
			return a.callMessage("report.config", []any{map[string]any{"errors": on}})
		}
	}
	return &command{
		description: "Show whether ODAC sends error reports",
		action:      (*app).reportStatus,
		sub: []entry{
			{"on", &command{
				description: "Send error reports when something in ODAC fails",
				action:      set(true),
			}},
			{"off", &command{
				description: "Stop sending error reports and delete the waiting ones",
				action:      set(false),
			}},
			{"show", &command{
				description: "Print the waiting reports and the last ones sent, exactly as they are sent",
				action: func(a *app, _ []string) int {
					return a.call("report.list", []any{}, false)
				},
			}},
		},
	}
}

type reportState struct {
	Errors string `json:"errors"`
	Locked bool   `json:"locked"`
}

// reportConsent asks the server for the owner's choice.
func (a *app) reportConsent() (reportState, *apiproto.Response, error) {
	var st reportState
	auth, _ := a.cfg.Map("api")["auth"].(string)
	resp, err := a.client.Call(apiproto.Request{Auth: auth, Action: "report.config", Data: []any{}}, nil)
	if err == nil && resp.Result {
		err = json.Unmarshal(resp.Data, &st)
	}
	return st, resp, err
}

func (a *app) reportStatus(_ []string) int {
	if !a.check() {
		fmt.Fprintln(a.errOut, "Odac server is not running.")
		return 1
	}
	st, resp, err := a.reportConsent()
	if err != nil {
		fmt.Fprintln(a.errOut, "Socket error:", err)
		return 1
	}
	(&renderer{out: a.out, errOut: a.errOut, messageOnly: true}).final(resp)
	if !resp.Result {
		return 1
	}
	fmt.Fprintln(a.out, reportSummary())
	fmt.Fprintln(a.out)
	switch {
	case st.Locked:
	case st.Errors == service.On:
		fmt.Fprintln(a.out, __("Turn them off with: %s", "odac report off"))
	default:
		fmt.Fprintln(a.out, __("Turn them on with: %s", "odac report on"))
	}
	fmt.Fprintln(a.out, __("See every report with: %s", "odac report show"))
	return 0
}

func reportSummary() string {
	return __("When something in ODAC fails, a report tells its developers the kind of error, the place in ODAC's code, the ODAC version and the operating system. It holds no app names, domains, logs, files or passwords.")
}

// askReports asks once whether to send error reports, after the server was linked. A
// script gets no question, and reports stay off until somebody answers.
func (a *app) askReports() {
	if a.terminal == nil || !a.terminal() {
		return
	}
	st, resp, err := a.reportConsent()
	if err != nil || !resp.Result || st.Locked || st.Errors != service.Unset {
		return
	}
	fmt.Fprintln(a.out, "\n"+reportSummary())
	answer := strings.ToLower(a.question(__("Send error reports? You can change this at any time with odac report. [y/N]: ")))
	a.callMessage("report.config", []any{map[string]any{"errors": answer == "y" || answer == "yes"}})
}

// onTerminal reports whether a person sits at both ends of the CLI.
func onTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}
