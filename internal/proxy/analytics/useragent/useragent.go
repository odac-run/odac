// Package useragent turns a raw User-Agent into the coarse fields analytics stores: bot or
// not (with a named crawler group), device class, OS and browser with their major
// versions. It is pure Go over embedded lists, so it needs no network and no cgo, and it
// runs on hostile input inside the proxy's crash domain: it never panics, reads at most
// MaxInspect bytes of a header and allocates nothing per call. Every string it returns
// comes from its own tables, never from the header, so nothing a client sends is copied
// out of it.
package useragent

import (
	"bufio"
	"bytes"
	_ "embed"
	"fmt"
	"hash/maphash"
	"strconv"
	"strings"
	"sync"

	"odac/internal/proxy/analytics"
)

const (
	// MaxInspect is how much of a User-Agent is read. Real ones stay well under it; the
	// rest of a longer one cannot change what the first part already says.
	MaxInspect = 1024

	// DefaultCacheSize is how many distinct User-Agents each cache generation keeps. Most
	// traffic comes from a few hundred browsers, so nearly every request is a hit.
	DefaultCacheSize = 4096

	// maxVersion bounds a reported major version; anything larger is not a real release.
	maxVersion = 999

	// OtherBot names a bot the lists do not know.
	OtherBot = "Other"
)

// Devices, as the wire contract spells them (§9.6).
const (
	Desktop = "desktop"
	Mobile  = "mobile"
	Tablet  = "tablet"
	Other   = "other"
)

//go:embed bots.txt
var botList string

type bot struct {
	token []byte
	name  string
	group string
}

// groups is the closed set of bot groups (§9.6).
var groups = map[string]bool{"ai": true, "search": true, "seo": true, "social": true, "monitor": true, "other": true}

var (
	bots = mustParseBots(botList)
	// botsByFirst lists, for each byte, the indexes of the tokens starting with it in
	// list order, so one pass over the header finds every listed token.
	botsByFirst = func() (idx [256][]uint16) {
		for i, b := range bots {
			idx[b.token[0]] = append(idx[b.token[0]], uint16(i))
		}
		return idx
	}()
	versions = func() (v [maxVersion + 1]string) {
		for i := range v {
			v[i] = strconv.Itoa(i)
		}
		return v
	}()
	// macVersions holds "10.0" to "10.15", the macOS releases that still had a minor
	// number in their marketing name.
	macVersions = func() (v [16]string) {
		for i := range v {
			v[i] = "10." + strconv.Itoa(i)
		}
		return v
	}()
)

// genericBot holds substrings that mark an unlisted automated client. "cubot" is a
// phone brand and is excused below.
var genericBot = [][]byte{
	[]byte("bot"), []byte("crawl"), []byte("spider"), []byte("scrape"), []byte("headless"),
	[]byte("http://"), []byte("https://"), []byte("+http"), []byte("mailto:"), []byte("preview"),
}

func mustParseBots(src string) []bot {
	var out []bot
	sc := bufio.NewScanner(strings.NewReader(src))
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || text[0] == '#' {
			continue
		}
		parts := strings.Split(text, "|")
		if len(parts) != 3 || !groups[parts[0]] || parts[1] == "" || len(parts[1]) > 64 {
			panic(fmt.Sprintf("useragent: bots.txt line %d is malformed", line))
		}
		for _, tok := range strings.Split(parts[2], ",") {
			if tok == "" || tok != strings.ToLower(tok) {
				panic(fmt.Sprintf("useragent: bots.txt line %d has a bad token", line))
			}
			out = append(out, bot{token: []byte(tok), name: parts[1], group: parts[0]})
		}
	}
	return out
}

// Parser classifies User-Agents and remembers recent answers. The cache is keyed by a
// seeded hash of the header, so it never holds the header itself. Safe for concurrent
// use, although the aggregator is its only caller.
type Parser struct {
	mu   sync.Mutex
	seed maphash.Seed
	size int
	cur  map[uint64]analytics.Agent
	prev map[uint64]analytics.Agent
}

// New creates a parser whose cache keeps up to cacheSize answers per generation
// (DefaultCacheSize when not positive; two generations live at once).
func New(cacheSize int) *Parser {
	if cacheSize <= 0 {
		cacheSize = DefaultCacheSize
	}
	return &Parser{
		seed: maphash.MakeSeed(),
		size: cacheSize,
		cur:  make(map[uint64]analytics.Agent, cacheSize),
	}
}

// Parse implements analytics.AgentParser.
func (p *Parser) Parse(userAgent string) analytics.Agent {
	key := maphash.String(p.seed, userAgent)
	p.mu.Lock()
	defer p.mu.Unlock()
	if a, ok := p.cur[key]; ok {
		return a
	}
	a, ok := p.prev[key]
	if !ok {
		a = Parse(userAgent)
	}
	if len(p.cur) >= p.size {
		p.prev, p.cur = p.cur, make(map[uint64]analytics.Agent, p.size)
	}
	p.cur[key] = a
	return a
}

// Parse classifies one User-Agent without a cache.
func Parse(userAgent string) analytics.Agent {
	var buf [MaxInspect]byte
	n := min(len(userAgent), MaxInspect)
	for i := 0; i < n; i++ {
		c := userAgent[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	ua := buf[:n]

	if name, group, ok := detectBot(ua); ok {
		return analytics.Agent{Bot: true, BotGroup: group, BotName: name, Device: Other}
	}
	var a analytics.Agent
	a.OS, a.OSVersion = detectOS(ua)
	a.Browser, a.BrowserVersion = detectBrowser(ua)
	a.Device = detectDevice(ua, a.OS)
	return a
}

func detectBot(ua []byte) (name, group string, ok bool) {
	if len(bytes.TrimSpace(ua)) == 0 {
		return OtherBot, "other", true
	}
	best := len(bots)
	for i := range ua {
		for _, j := range botsByFirst[ua[i]] {
			if int(j) >= best {
				break
			}
			if bytes.HasPrefix(ua[i:], bots[j].token) {
				best = int(j)
				break
			}
		}
	}
	if best < len(bots) {
		return bots[best].name, bots[best].group, true
	}
	for _, tok := range genericBot {
		if idx := bytes.Index(ua, tok); idx >= 0 {
			if string(tok) == "bot" && idx >= 2 && string(ua[idx-2:idx]) == "cu" && bytes.Count(ua, tok) == 1 {
				continue
			}
			return OtherBot, "other", true
		}
	}
	// Every browser and in-app web view still opens with "Mozilla/"; old Opera opened
	// with "Opera/". Anything else is a library, a script or a native app's API client.
	if !bytes.HasPrefix(ua, []byte("mozilla/")) && !bytes.HasPrefix(ua, []byte("opera/")) {
		return OtherBot, "other", true
	}
	return "", "", false
}

// OS version readers. A plain switch rather than function values, since an indirect
// call would move the stack buffer Parse lowercases into onto the heap.
const (
	verNone = iota
	verAfter
	verWindows
	verMac
)

type osRule struct {
	token  []byte
	name   string
	ver    int
	tokens [][]byte // where verAfter reads, first found wins
}

func toks(s ...string) [][]byte {
	out := make([][]byte, len(s))
	for i, t := range s {
		out[i] = []byte(t)
	}
	return out
}

var osRules = []osRule{
	{[]byte("xbox"), "Xbox", verNone, nil},
	{[]byte("playstation"), "PlayStation", verNone, nil},
	{[]byte("windows phone"), "Windows Phone", verAfter, toks("windows phone os ", "windows phone ")},
	{[]byte("windows nt "), "Windows", verWindows, nil},
	{[]byte("windows"), "Windows", verNone, nil},
	{[]byte("harmonyos"), "HarmonyOS", verNone, nil},
	{[]byte("kaios"), "KaiOS", verAfter, toks("kaios/")},
	{[]byte("iphone"), "iOS", verAfter, toks("iphone os ", "cpu os ")},
	{[]byte("ipad"), "iOS", verAfter, toks("cpu os ", "iphone os ")},
	{[]byte("ipod"), "iOS", verAfter, toks("iphone os ", "cpu os ")},
	{[]byte("android"), "Android", verAfter, toks("android ")},
	{[]byte("cros"), "ChromeOS", verNone, nil},
	{[]byte("mac os x"), "macOS", verMac, nil},
	{[]byte("macintosh"), "macOS", verNone, nil},
	{[]byte("tizen"), "Tizen", verAfter, toks("tizen ")},
	{[]byte("web0s"), "webOS", verNone, nil},
	{[]byte("webos"), "webOS", verNone, nil},
	{[]byte("freebsd"), "FreeBSD", verNone, nil},
	{[]byte("openbsd"), "OpenBSD", verNone, nil},
	{[]byte("linux"), "Linux", verNone, nil},
}

func detectOS(ua []byte) (string, string) {
	for i := range osRules {
		r := &osRules[i]
		at := bytes.Index(ua, r.token)
		if at < 0 {
			continue
		}
		switch r.ver {
		case verAfter:
			for _, t := range r.tokens {
				if j := bytes.Index(ua, t); j >= 0 {
					return r.name, major(ua[j+len(t):])
				}
			}
			return r.name, ""
		case verWindows:
			return r.name, windowsVersion(ua, at)
		case verMac:
			return r.name, macVersion(ua, at)
		}
		return r.name, ""
	}
	return "", ""
}

type browserRule struct {
	token []byte
	name  string
	// verToken, when set, is where the version is read instead of after token.
	verToken []byte
}

// browserRules is ordered: browsers built on Chromium or WebKit also send "chrome/" and
// "safari/", so every derivative is checked before the engine it carries.
var browserRules = []browserRule{
	{[]byte("edg/"), "Edge", nil},
	{[]byte("edga/"), "Edge", nil},
	{[]byte("edgios/"), "Edge", nil},
	{[]byte("edge/"), "Edge", nil},
	{[]byte("opera mini/"), "Opera Mini", nil},
	{[]byte("opr/"), "Opera", nil},
	{[]byte("opios/"), "Opera", nil},
	{[]byte("opt/"), "Opera", nil},
	{[]byte("opera"), "Opera", []byte("version/")},
	{[]byte("samsungbrowser/"), "Samsung Internet", nil},
	{[]byte("yabrowser/"), "Yandex Browser", nil},
	{[]byte("ucbrowser/"), "UC Browser", nil},
	{[]byte("vivaldi/"), "Vivaldi", nil},
	{[]byte("whale/"), "Whale", nil},
	{[]byte("miuibrowser/"), "MIUI Browser", nil},
	{[]byte("huaweibrowser/"), "Huawei Browser", nil},
	{[]byte("silk/"), "Silk", nil},
	{[]byte("ddg/"), "DuckDuckGo", nil},
	{[]byte("duckduckgo/"), "DuckDuckGo", nil},
	{[]byte("fban/"), "Facebook", []byte("fbav/")},
	{[]byte("fbav/"), "Facebook", nil},
	{[]byte("instagram "), "Instagram", nil},
	{[]byte("bytedancewebview"), "TikTok", nil},
	{[]byte("musical_ly"), "TikTok", nil},
	{[]byte("snapchat/"), "Snapchat", nil},
	{[]byte("gsa/"), "Google App", nil},
	{[]byte("fxios/"), "Firefox", nil},
	{[]byte("firefox/"), "Firefox", nil},
	{[]byte("crios/"), "Chrome", nil},
	{[]byte("; wv)"), "Android WebView", []byte("chrome/")},
	{[]byte("chromium/"), "Chromium", nil},
	{[]byte("chrome/"), "Chrome", nil},
	{[]byte("msie "), "Internet Explorer", nil},
	{[]byte("trident/"), "Internet Explorer", []byte("rv:")},
	{[]byte("version/"), "Safari", nil},
	{[]byte("safari/"), "Safari", []byte("version/")},
}

func detectBrowser(ua []byte) (string, string) {
	for i := range browserRules {
		r := &browserRules[i]
		at := bytes.Index(ua, r.token)
		if at < 0 {
			continue
		}
		if r.verToken != nil {
			if v := bytes.Index(ua, r.verToken); v >= 0 {
				return r.name, major(ua[v+len(r.verToken):])
			}
			return r.name, ""
		}
		return r.name, major(ua[at+len(r.token):])
	}
	return "", ""
}

var (
	tabletTokens = [][]byte{[]byte("ipad"), []byte("tablet"), []byte("kindle"), []byte("silk/"), []byte("playbook")}
	mobileTokens = [][]byte{[]byte("mobi"), []byte("iphone"), []byte("ipod"), []byte("opera mini"), []byte("blackberry")}
	tvTokens     = [][]byte{
		[]byte("smart-tv"), []byte("smarttv"), []byte("hbbtv"), []byte("appletv"), []byte("crkey"),
		[]byte("roku"), []byte("nintendo"), []byte("googletv"), []byte("android tv"),
	}
)

func detectDevice(ua []byte, os string) string {
	switch os {
	case "Xbox", "PlayStation", "Tizen", "webOS":
		return Other
	}
	if containsAny(ua, tvTokens) {
		return Other
	}
	if containsAny(ua, tabletTokens) {
		return Tablet
	}
	switch os {
	case "Android":
		if bytes.Contains(ua, []byte("mobile")) {
			return Mobile
		}
		return Tablet
	case "iOS", "Windows Phone", "KaiOS":
		return Mobile
	}
	if containsAny(ua, mobileTokens) {
		return Mobile
	}
	switch os {
	case "Windows", "macOS", "Linux", "ChromeOS", "FreeBSD", "OpenBSD":
		return Desktop
	}
	return Other
}

func containsAny(ua []byte, tokens [][]byte) bool {
	for _, t := range tokens {
		if bytes.Contains(ua, t) {
			return true
		}
	}
	return false
}

func windowsVersion(ua []byte, at int) string {
	v := ua[at+len("windows nt "):]
	switch {
	case bytes.HasPrefix(v, []byte("10.")):
		return "10"
	case bytes.HasPrefix(v, []byte("6.3")):
		return "8.1"
	case bytes.HasPrefix(v, []byte("6.2")):
		return "8"
	case bytes.HasPrefix(v, []byte("6.1")):
		return "7"
	case bytes.HasPrefix(v, []byte("6.0")):
		return "Vista"
	case bytes.HasPrefix(v, []byte("5.1")), bytes.HasPrefix(v, []byte("5.2")):
		return "XP"
	}
	return ""
}

// macVersion reports "10.x" for the releases named that way and the major number from
// macOS 11 on. Safari froze its report at 10.15.7, so newer Macs mostly read 10.15.
func macVersion(ua []byte, at int) string {
	v := ua[at+len("mac os x"):]
	if len(v) == 0 || v[0] != ' ' {
		return ""
	}
	v = v[1:]
	maj, n := number(v)
	if n == 0 {
		return ""
	}
	if maj != 10 {
		if maj > maxVersion {
			return ""
		}
		return versions[maj]
	}
	if n < len(v) && (v[n] == '_' || v[n] == '.') {
		if minor, m := number(v[n+1:]); m > 0 && minor < len(macVersions) {
			return macVersions[minor]
		}
	}
	return versions[10]
}

// major returns the leading decimal number of v as a string from the version table, or
// "" when v does not start with one in range.
func major(v []byte) string {
	n, digits := number(v)
	if digits == 0 || n > maxVersion {
		return ""
	}
	return versions[n]
}

// number parses up to four leading digits; more digits read as out of range.
func number(v []byte) (n, digits int) {
	for digits < len(v) && v[digits] >= '0' && v[digits] <= '9' {
		if digits == 4 {
			return maxVersion + 1, digits
		}
		n = n*10 + int(v[digits]-'0')
		digits++
	}
	return n, digits
}
