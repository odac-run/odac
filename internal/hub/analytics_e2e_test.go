package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/gzip"

	"odac/internal/analytics"
	"odac/internal/config"
	"odac/internal/jscanon"
	proxyanalytics "odac/internal/proxy/analytics"
	"odac/internal/proxy/analytics/useragent"
	"odac/internal/proxy/api"
	proxyconfig "odac/internal/proxy/config"
	"odac/internal/proxy/proxy"
	"odac/internal/proxysig"
)

const (
	e2eBrowserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15"
	e2eBotUA     = "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"
	e2eTunnelIP  = "203.0.113.7"
)

// e2eStack is odac-proxy's analytics as cmd/odac-proxy wires it (capture around the
// firewall and the proxy, aggregator, collector, control API) in front of a real backend,
// plus the capture of one tunnel.
type e2eStack struct {
	public, tunnel, control *httptest.Server

	prx        *proxy.Proxy
	ctrl       *proxyanalytics.Control
	aggregator *proxyanalytics.Aggregator
	backend    int

	// collectorAhead moves the collector's clock forward, so buckets close without waiting.
	collectorAhead atomic.Int64

	svc atomic.Pointer[analytics.Service]
}

func newE2EStack(t *testing.T) *e2eStack {
	t.Helper()
	s := &e2eStack{}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("X-Odac") == "ajaxload":
			// The ODAC framework's answer to Odac.load: a rendered navigation carries
			// X-Odac-Page (empty for a page without a name), a skeleton change does not.
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/changed" {
				io.WriteString(w, `{"skeletonChanged":true}`)
				return
			}
			w.Header().Set("X-Odac-Page", "")
			io.WriteString(w, `{"output":{}}`)
		case r.URL.Path == "/old", strings.HasPrefix(r.URL.Path, "/api/webhook/"):
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "not found")
		case strings.HasSuffix(r.URL.Path, ".js"):
			w.Header().Set("Content-Type", "text/javascript")
			io.WriteString(w, "console.log(1)")
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, "<html><body>hi</body></html>")
		}
	}))
	t.Cleanup(backend.Close)
	s.backend = backend.Listener.Addr().(*net.TCPAddr).Port

	capture := proxyanalytics.NewCapture(proxyanalytics.DefaultQueueSize)
	settings := proxyanalytics.NewSettings()
	collector := proxyanalytics.NewCollector(settings, proxyanalytics.CollectorOptions{
		QueueDropped: capture.Dropped,
		Now:          func() time.Time { return time.Now().Add(time.Duration(s.collectorAhead.Load())) },
	})
	s.prx = proxy.NewProxy()
	fw := proxy.NewFirewall(proxyconfig.Firewall{})
	s.aggregator = proxyanalytics.NewAggregator(capture, proxyanalytics.Deps{
		Sites:  s.prx,
		Policy: settings,
		Agents: useragent.New(0),
		Hasher: proxyanalytics.NewSalt(filepath.Join(t.TempDir(), "analytics_salt"), nil),
		Visits: proxyanalytics.NewVisits(0),
		Sink:   collector,
		Logf:   t.Logf,
	})
	s.aggregator.Start()
	t.Cleanup(s.aggregator.Stop)
	s.prx.SetCapture(capture)

	s.public = httptest.NewServer(capture.Wrap(fw.Check(s.prx)))
	t.Cleanup(s.public.Close)

	// The tunnel's own server, as serveTunnel builds it: the capture with the tunnel's
	// domain around a reverse proxy to the app.
	target, _ := url.Parse(backend.URL)
	s.tunnel = httptest.NewServer(capture.WrapTunnel("tun.test", httputil.NewSingleHostReverseProxy(target)))
	t.Cleanup(s.tunnel.Close)

	s.ctrl = &proxyanalytics.Control{Settings: settings, Collector: collector}
	apiServer := api.NewServer(s.prx, fw, &api.Readiness{})
	apiServer.SetAnalytics(s.ctrl)
	s.control = httptest.NewServer(apiServer)
	t.Cleanup(s.control.Close)
	return s
}

// DrainAnalytics implements analytics.Proxy through the proxy's control API.
func (s *e2eStack) DrainAnalytics() ([]byte, error) {
	resp, err := http.Get(s.control.URL + "/analytics/drain")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// SyncConfig implements analytics.Proxy: the payload dataplane.buildPayload sends, with
// every record's and tunnel's block from the service, through its JSON wire form. The
// tunnel entry is applied to analytics only, since a proxy handed a tunnel dials ODAC Cloud.
func (s *e2eStack) SyncConfig() {
	svc := s.svc.Load()
	payload := map[string]any{
		"domains": map[string]any{"shop.test": map[string]any{
			"domain": "shop.test", "port": s.backend, "containerIP": "127.0.0.1", "cert": map[string]any{},
			"subdomain": []any{}, "analytics": svc.Site("shop.test"),
		}},
		"firewall": map[string]any{"enabled": false},
		"ssl":      nil,
		"tunnels": []any{map[string]any{
			"domain": "tun.test", "host": "127.0.0.1", "port": s.backend, "token": "x", "analytics": svc.Site("tun.test"),
		}},
		"analytics": map[string]any{"geo": svc.GeoPath()},
	}
	raw, _ := json.Marshal(payload)
	var cfg proxyconfig.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		panic(err)
	}
	s.ctrl.Configure(&cfg)
	s.prx.UpdateConfig(cfg.Domains, cfg.SSL, nil, cfg.Memory)
}

func (s *e2eStack) get(t *testing.T, srv *httptest.Server, host, target string, header map[string]string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s%s: %v", host, target, err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

type e2eClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *e2eClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *e2eClock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// TestAnalyticsEndToEnd follows real requests from the proxy's handler stack through the
// aggregator, the drain, odac-server's spool and the signed hub link to the batch the
// Cloud decodes, then the ack and the resend of an unacked batch.
func TestAnalyticsEndToEnd(t *testing.T) {
	stack := newE2EStack(t)
	clock := &e2eClock{now: time.Now()}
	base := t.TempDir()
	spoolDir := filepath.Join(base, "analytics", "spool")
	store, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := analytics.New(store, stack, analytics.Options{
		BaseDir: base,
		Now:     clock.Now,
		Spool:   analytics.NewSpool(spoolDir, analytics.SpoolOptions{Now: clock.Now}),
	})
	stack.svc.Store(svc)
	stack.SyncConfig() // what the proxy runs with before the hub speaks: everything off

	fx := newHubFixture(t, func(f *hubFixture) { f.stats = svc })
	fx.connect()
	fx.waitIdle()

	command := func(id, action string, payload any) map[string]any {
		t.Helper()
		fx.cloud.send(t, jscanon.Obj{
			{K: "id", V: id},
			{K: "type", V: "command"},
			{K: "data", V: map[string]any{"action": action, "payload": payload}},
			{K: "timestamp", V: time.Now().Unix()},
		})
		resp := fx.cloud.next(t)
		data, _ := resp["data"].(map[string]any)
		if resp["type"] != "command.response" || data["id"] != id || data["success"] != true {
			t.Fatalf("%s response = %v", action, resp)
		}
		return data
	}
	command("cfg-1", "analytics.config", map[string]any{
		"v":       float64(1),
		"default": map[string]any{"on": true, "pageviews": true, "bucket": float64(60), "top": float64(10)},
		"sites":   map[string]any{},
		"geo":     nil,
	})
	if got := stack.ctrl.Settings.Site("tun.test"); got.Bucket != 60 || !got.On {
		t.Fatalf("tunnel settings after analytics.config: %+v", got)
	}

	browser := map[string]string{"User-Agent": e2eBrowserUA, "Accept-Language": "tr-TR,tr;q=0.9,en;q=0.8"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range browser {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	started := time.Now()
	requests := []struct {
		srv    *httptest.Server
		host   string
		target string
		header map[string]string
		status int
	}{
		// A pageview from a search result, with a secret in the query and a referrer path.
		{stack.public, "shop.test", "/blog/post?utm_source=hn&utm_campaign=launch&token=s3cr3t", with(map[string]string{
			"Referer": "https://www.News.ycombinator.com/item?id=42", "Accept": "text/html,application/xhtml+xml",
			"Sec-Fetch-Dest": "document",
		}), 200},
		// An asset of that page.
		{stack.public, "shop.test", "/app.js", with(map[string]string{"Referer": "https://shop.test/blog/post"}), 200},
		// An internal broken link.
		{stack.public, "shop.test", "/old?session=abc", with(map[string]string{"Referer": "https://shop.test/blog/post?x=1", "Accept": "text/html"}), 404},
		// Secrets in the path are masked in every row: a pageview with a reset token and a
		// 404 for a webhook URL.
		{stack.public, "shop.test", "/reset/550e8400-e29b-41d4-a716-446655440000", with(map[string]string{"Accept": "text/html"}), 200},
		{stack.public, "shop.test", "/api/webhook/" + strings.Repeat("0123456789abcdef", 4), browser, 404},
		// A crawler: counted as a bot, never a pageview.
		{stack.public, "shop.test", "/", map[string]string{"User-Agent": e2eBotUA, "Accept": "text/html"}, 200},
		// ODAC soft navigations (§9.1a): an in-site Odac.load counts, a skeleton change
		// does not (the full load that follows counts on its own), and neither does an
		// htmx fragment, although it is a 200 text/html answer.
		{stack.public, "shop.test", "/docs/intro", with(map[string]string{
			"X-Odac": "ajaxload", "X-Odac-Load": "content", "Referer": "https://shop.test/blog/post",
		}), 200},
		{stack.public, "shop.test", "/changed", with(map[string]string{"X-Odac": "ajaxload"}), 200},
		{stack.public, "shop.test", "/list", with(map[string]string{"HX-Request": "true", "Accept": "text/html"}), 200},
		// A tunnel pageview: the visitor address comes from the Cloud's header.
		{stack.tunnel, "tun.test", "/welcome", with(map[string]string{
			"Accept": "text/html", proxysig.HeaderRemoteAddress: e2eTunnelIP,
		}), 200},
	}
	for _, r := range requests {
		if got := stack.get(t, r.srv, r.host, r.target, r.header); got != r.status {
			t.Fatalf("GET %s%s = %d, want %d", r.host, r.target, got, r.status)
		}
	}
	ended := time.Now()

	deadline := time.Now().Add(5 * time.Second)
	for stack.aggregator.Stats().Records < uint64(len(requests)) {
		if time.Now().After(deadline) {
			t.Fatalf("aggregator stats %+v", stack.aggregator.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := stack.aggregator.Stats(); st.Pageviews != 4 || st.Bots != 1 || st.Dropped != 0 || st.Panics != 0 {
		t.Fatalf("aggregator stats %+v", st)
	}

	// Close every bucket, then let odac-server's drain loop pull it into the spool.
	stack.collectorAhead.Store(int64(10 * time.Minute))
	svc.DrainOnce()
	if files := spoolFiles(t, spoolDir); len(files) != 1 {
		t.Fatalf("spool after drain: %v", files)
	}

	runBatchTask := func() {
		fx.h.mu.Lock()
		fx.h.commands["analytics.batch"].lastRun = fx.h.now().Add(-time.Hour)
		fx.h.mu.Unlock()
		fx.h.Check()
		fx.waitIdle()
	}
	runBatchTask()
	id, body := nextBatch(t, fx)
	checkBatch(t, body, started, ended)

	// Not acked: nothing goes out before ResendAfter, the same batch after it.
	clock.add(analytics.ResendAfter - time.Second)
	runBatchTask()
	fx.cloud.expectNone(t, 200*time.Millisecond)
	clock.add(2 * time.Second)
	runBatchTask()
	again, againBody := nextBatch(t, fx)
	if again != id || !bytes.Equal(againBody, body) {
		t.Fatalf("resent batch %s differs from %s", again, id)
	}

	data := command("ack-1", "analytics.ack", map[string]any{"v": float64(1), "ids": []any{id}})
	if res, _ := data["data"].(map[string]any); res == nil || res["deleted"] != float64(1) {
		t.Fatalf("ack answer %v", data)
	}
	if files := spoolFiles(t, spoolDir); len(files) != 0 {
		t.Fatalf("spool after ack: %v", files)
	}
	clock.add(analytics.ResendAfter + time.Second)
	runBatchTask()
	fx.cloud.expectNone(t, 200*time.Millisecond)
}

func spoolFiles(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, de := range des {
		if strings.HasSuffix(de.Name(), ".gz") {
			out = append(out, de.Name())
		}
	}
	return out
}

// nextBatch reads one analytics.batch message and returns its id and decoded body.
func nextBatch(t *testing.T, fx *hubFixture) (string, []byte) {
	t.Helper()
	msg := fx.cloud.next(t) // verifies the signature
	data, _ := msg["data"].(map[string]any)
	inner, _ := data["data"].(map[string]any)
	if msg["type"] != "analytics.batch" || data["result"] != true || inner["v"] != float64(1) || inner["enc"] != "gzip" {
		t.Fatalf("batch envelope %v", msg)
	}
	id, _ := inner["id"].(string)
	if len(id) < 16 || len(id) > 32 || strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789") != "" {
		t.Fatalf("batch id %q", id)
	}
	gz, err := base64.StdEncoding.DecodeString(inner["body"].(string))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return id, body
}

// checkBatch asserts the decoded §9.6 body exactly, after checking and blanking the
// values that depend on the clock or the day's salt.
func checkBatch(t *testing.T, body []byte, started, ended time.Time) {
	t.Helper()
	for _, secret := range []string{
		"s3cr3t", "token", "session", "item?id", "id=42", "/item", "x=1", "127.0.0.1", e2eTunnelIP,
		"Macintosh", "AppleWebKit", "Googlebot/2.1", "google.com/bot", "tr-TR", "q=0.9", "News",
	} {
		if bytes.Contains(body, []byte(secret)) {
			t.Errorf("batch leaks %q: %s", secret, body)
		}
	}

	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("batch body %s: %v", body, err)
	}
	startMS, endMS := started.UnixMilli(), ended.UnixMilli()
	visitors := map[string]bool{}
	for _, pv := range got["pageviews"].([]any) {
		m := pv.(map[string]any)
		if ts := int64(m["t"].(float64)); ts < startMS || ts > endMS {
			t.Errorf("pageview t %d outside [%d, %d]", ts, startMS, endMS)
		}
		for _, k := range []string{"visitor", "visit"} {
			s, ok := m[k].(string)
			if n, err := strconv.ParseUint(s, 10, 64); !ok || err != nil || n == 0 {
				t.Errorf("pageview %s = %v, want a decimal uint64 string", k, m[k])
			}
		}
		visitors[m["visitor"].(string)] = true
		if d, ok := m["duration_ms"].(float64); !ok || d < 0 {
			t.Errorf("pageview duration_ms %v", m["duration_ms"])
		}
		m["t"], m["visitor"], m["visit"], m["duration_ms"] = 0.0, "", "", 0.0
	}
	if len(visitors) != 2 {
		t.Errorf("visitors %v: a public and a tunnel visitor hash alike", visitors)
	}
	for _, section := range []string{"health", "notfound", "bots"} {
		for _, row := range got[section].([]any) {
			m := row.(map[string]any)
			ts := int64(m["t"].(float64))
			if ts%60_000 != 0 || ts > endMS || ts < startMS-60_000 {
				t.Errorf("%s t %d is not the 60 s bucket of the requests", section, ts)
			}
			m["t"] = 0.0
			if section == "health" {
				var n float64
				for _, c := range m["latency"].([]any) {
					n += c.(float64)
				}
				if n != m["count"].(float64) {
					t.Errorf("health latency %v does not add up to count %v", m["latency"], m["count"])
				}
				if b := m["bytes"].(float64); b <= 0 {
					t.Errorf("health bytes %v", b)
				}
				m["latency"], m["duration_ms"], m["bytes"] = nil, 0.0, 0.0
			}
		}
		slices.SortFunc(got[section].([]any), func(a, b any) int {
			ka, _ := json.Marshal(a)
			kb, _ := json.Marshal(b)
			return bytes.Compare(ka, kb)
		})
	}

	// Live samples (D24): every request but the 2xx script, at its end time.
	for _, row := range got["live"].([]any) {
		m := row.(map[string]any)
		if ts := int64(m["t"].(float64)); ts < startMS || ts > endMS {
			t.Errorf("live t %d outside [%d, %d]", ts, startMS, endMS)
		}
		m["t"] = 0.0
	}
	slices.SortFunc(got["live"].([]any), func(a, b any) int {
		ka, _ := json.Marshal(a)
		kb, _ := json.Marshal(b)
		return bytes.Compare(ka, kb)
	})

	pageview := func(site, path, referrer, utmSource, utmCampaign string) map[string]any {
		return map[string]any{
			"t": 0.0, "site": site, "path": path, "referrer": referrer,
			"utm_source": utmSource, "utm_medium": "", "utm_campaign": utmCampaign, "utm_term": "", "utm_content": "",
			"country": "", "region": "", "city": "", "lang": "tr",
			"device": "desktop", "os": "macOS", "os_version": "10.15", "browser": "Safari", "browser_version": "18",
			"visitor": "", "visit": "", "status": 200.0, "duration_ms": 0.0,
		}
	}
	health := func(site, path string, status float64, kind string) map[string]any {
		return map[string]any{
			"t": 0.0, "bucket": 60.0, "site": site, "path": path, "status": status, "kind": kind,
			"count": 1.0, "bytes": 0.0, "duration_ms": 0.0, "latency": nil,
		}
	}
	live := func(site, path string, status float64, kind string, bot bool) map[string]any {
		return map[string]any{
			"t": 0.0, "site": site, "path": path, "status": status, "kind": kind, "bot": bot,
			"country": "", "region": "", "city": "",
		}
	}
	want := map[string]any{
		"v": 1.0,
		"pageviews": []any{
			pageview("shop.test", "/blog/post", "news.ycombinator.com", "hn", "launch"),
			pageview("shop.test", "/reset/:id", "", "", ""),
			pageview("shop.test", "/docs/intro", "", "", ""),
			pageview("tun.test", "/welcome", "", "", ""),
		},
		"health": sortedJSON(
			health("shop.test", "/blog/post", 200, "html"),
			health("shop.test", "/app.js", 200, "js"),
			health("shop.test", "/old", 404, "other"),
			health("shop.test", "/reset/:id", 200, "html"),
			health("shop.test", "/api/webhook/:id", 404, "other"),
			health("shop.test", "/", 200, "html"),
			health("shop.test", "/docs/intro", 200, "json"),
			health("shop.test", "/changed", 200, "json"),
			health("shop.test", "/list", 200, "html"),
			health("tun.test", "/welcome", 200, "html"),
		),
		"notfound": sortedJSON(
			map[string]any{"t": 0.0, "bucket": 60.0, "site": "shop.test", "path": "/old", "referrer": "self", "count": 1.0},
			map[string]any{"t": 0.0, "bucket": 60.0, "site": "shop.test", "path": "/api/webhook/:id", "referrer": "", "count": 1.0},
		),
		"bots": []any{map[string]any{"t": 0.0, "bucket": 60.0, "site": "shop.test", "group": "search", "name": "Googlebot",
			"path": "/", "status": 200.0, "country": "", "count": 1.0}},
		"live": sortedJSON(
			live("shop.test", "/blog/post", 200, "html", false),
			live("shop.test", "/old", 404, "other", false),
			live("shop.test", "/reset/:id", 200, "html", false),
			live("shop.test", "/api/webhook/:id", 404, "other", false),
			live("shop.test", "/", 200, "html", true),
			live("shop.test", "/docs/intro", 200, "json", false),
			live("shop.test", "/changed", 200, "json", false),
			live("shop.test", "/list", 200, "html", false),
			live("tun.test", "/welcome", 200, "html", false),
		),
		"dropped": map[string]any{"pageviews": 0.0, "health": 0.0},
	}
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", "  ")
		w, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf("batch body\n%s\nwant\n%s", g, w)
	}
}

func sortedJSON(rows ...any) []any {
	slices.SortFunc(rows, func(a, b any) int {
		ka, _ := json.Marshal(a)
		kb, _ := json.Marshal(b)
		return bytes.Compare(ka, kb)
	})
	return rows
}
