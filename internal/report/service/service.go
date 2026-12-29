// Package service holds the owner's consent to error reports and answers the report.*
// commands of the Hub, the local API and the CLI. It is apart from internal/report because
// internal/api imports that package to report its own panics.
package service

import (
	"encoding/json"
	"sync"

	"odac/internal/api"
	"odac/internal/config"
	"odac/internal/lang"
	"odac/internal/logx"
	"odac/internal/report"
)

const (
	// configKey is the config store key: one boolean per consent scope. A missing scope
	// means the owner was never asked, which counts as no.
	configKey = "reports"

	// scopeErrors covers reports of ODAC's own errors. Another kind of data needs a scope of
	// its own: a yes to this one is not a yes to that.
	scopeErrors = "errors"

	maxAckIDs = 100
)

// Consent states as the CLI and the dashboard see them.
const (
	Unset = "unset"
	On    = "on"
	Off   = "off"
)

// Service is odac-server's error reporting.
type Service struct {
	cfg       *config.Store
	disabled  bool
	log       *logx.Logger
	collector *report.Collector

	// sending spans a batch's way through the link, so that turning reports off returns
	// only when nothing is leaving any more.
	sending sync.Mutex
}

// New creates the service. disabled (ODAC_REPORTS=off) overrides every consent. Enabled in
// opts is the service's to set.
func New(cfg *config.Store, disabled bool, opts report.Options) *Service {
	s := &Service{cfg: cfg, disabled: disabled, log: logx.New("Report")}
	opts.Enabled = s.enabled
	s.collector = report.NewCollector(opts)
	return s
}

// Start begins collecting crash files.
func (s *Service) Start() { s.collector.Start() }

// Stop ends the collecting and waits for the pass in progress.
func (s *Service) Stop() { s.collector.Stop() }

func (s *Service) consent() string {
	state := Unset
	s.cfg.View(func() {
		if on, ok := s.cfg.Map(configKey)[scopeErrors].(bool); ok {
			state = Off
			if on {
				state = On
			}
		}
	})
	return state
}

func (s *Service) enabled() bool { return !s.disabled && s.consent() == On }

// Configure answers report.config: it stores {"errors": bool} when the payload has it, and
// returns the state either way.
func (s *Service) Configure(payload any) api.Result {
	m, _ := payload.(map[string]any)
	if v, ok := m[scopeErrors]; ok {
		on, isBool := v.(bool)
		if !isBool {
			return api.Res(false, "errors must be true or false", map[string]any{"code": "bad_request"})
		}
		if on && s.disabled {
			return api.Res(false, s.message(), map[string]any{"code": "locked"})
		}
		s.set(on)
	}
	return api.Res(true, s.message(), map[string]any{scopeErrors: s.consent(), "locked": s.disabled})
}

func (s *Service) set(on bool) {
	s.sending.Lock()
	defer s.sending.Unlock()
	s.cfg.Mutate(func() {
		next := map[string]any{}
		for k, v := range s.cfg.Map(configKey) {
			next[k] = v
		}
		next[scopeErrors] = on
		s.cfg.Set(configKey, next)
	})
	if err := s.cfg.SaveDirty(); err != nil {
		s.log.Error("Saving the error report setting failed, trying again:", err.Error())
	}
	if on {
		return
	}
	// Deletes what waits. The collector's next pass tries again if this one fails.
	if err := s.collector.Collect(); err != nil {
		s.log.Error("Deleting the pending error reports failed, trying again:", err.Error())
	}
}

func (s *Service) message() string {
	switch {
	case s.disabled:
		return lang.T("Error reports are turned off on this server with ODAC_REPORTS=off.")
	case s.consent() == On:
		return lang.T("Error reports are on.")
	default:
		return lang.T("Error reports are off.")
	}
}

// List answers report.list with every report on this server.
func (s *Service) List() api.Result {
	l, err := s.collector.List()
	if err != nil {
		s.log.Error("Reading the error reports failed:", err.Error())
		return api.Res(false, "error reports unavailable")
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return api.Res(false, "error reports unavailable")
	}
	return api.Res(true, nil, json.RawMessage(raw))
}

// SendBatch hands the batch that is due, if any, to send, which reports whether the link
// took it.
func (s *Service) SendBatch(send func(id, body string) bool) {
	s.sending.Lock()
	defer s.sending.Unlock()
	b, err := s.collector.Next()
	if err != nil {
		s.log.Error("Preparing error reports failed:", err.Error())
		return
	}
	if b == nil || send(b.ID, b.Body) {
		return
	}
	if err := s.collector.Refused(b.ID); err != nil {
		s.log.Error("Keeping error reports for later failed:", err.Error())
	}
}

// Ack answers report.ack: the named batch has arrived.
func (s *Service) Ack(payload any) api.Result {
	m, _ := payload.(map[string]any)
	if v, ok := m["v"].(float64); !ok || v != report.BatchVersion {
		return api.Res(false, "unsupported report ack")
	}
	list, _ := m["ids"].([]any)
	var ids []string
	for _, v := range list[:min(len(list), maxAckIDs)] {
		if id, ok := v.(string); ok {
			ids = append(ids, id)
		}
	}
	n, err := s.collector.Ack(ids)
	if err != nil {
		return api.Res(false, "error reports unavailable")
	}
	return api.Res(true, map[string]any{"deleted": n})
}
