package useragent

import (
	"strings"
	"testing"
	"unicode/utf8"

	"odac/internal/proxy/analytics"
)

func TestParseBrowsers(t *testing.T) {
	cases := []struct {
		ua                       string
		device, os, osv, br, brv string
	}{
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36",
			Desktop, "Windows", "10", "Chrome", "140"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36 Edg/140.0.3485.54",
			Desktop, "Windows", "10", "Edge", "140"},
		{"Mozilla/5.0 (Windows NT 6.1; Win64; x64; rv:115.0) Gecko/20100101 Firefox/115.0",
			Desktop, "Windows", "7", "Firefox", "115"},
		{"Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0",
			Desktop, "Linux", "", "Firefox", "140"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15",
			Desktop, "macOS", "10.15", "Safari", "18"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36 OPR/122.0.0.0",
			Desktop, "macOS", "14", "Opera", "122"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1",
			Mobile, "iOS", "18", "Safari", "18"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/139.0.7258.76 Mobile/15E148 Safari/604.1",
			Mobile, "iOS", "17", "Chrome", "139"},
		{"Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1",
			Tablet, "iOS", "17", "Safari", "17"},
		{"Mozilla/5.0 (Linux; Android 14; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/28.0 Chrome/130.0.0.0 Mobile Safari/537.36",
			Mobile, "Android", "14", "Samsung Internet", "28"},
		{"Mozilla/5.0 (Linux; Android 13; SM-X700) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36",
			Tablet, "Android", "13", "Chrome", "139"},
		{"Mozilla/5.0 (Linux; Android 13; Pixel 7 Build/TQ3A.230805.001; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/116.0.0.0 Mobile Safari/537.36",
			Mobile, "Android", "13", "Android WebView", "116"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/430.0.0.30.110;FBBV/0]",
			Mobile, "iOS", "17", "Facebook", "430"},
		{"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/138.0.0.0 Safari/537.36",
			Desktop, "ChromeOS", "", "Chrome", "138"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64; Xbox; Xbox One) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/70.0.3538.102 Safari/537.36 Edge/18.19041",
			Other, "Xbox", "", "Edge", "18"},
		{"Mozilla/5.0 (Windows NT 6.1; WOW64; Trident/7.0; rv:11.0) like Gecko",
			Desktop, "Windows", "7", "Internet Explorer", "11"},
		{"Mozilla/5.0 (Linux; Android 10; CUBOT X30) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36",
			Mobile, "Android", "10", "Chrome", "120"},
		{"Opera/9.80 (Windows NT 6.1) Presto/2.12.388 Version/12.16",
			Desktop, "Windows", "7", "Opera", "12"},
		{"Mozilla/5.0 (Linux; Android 9; AFTMM) AppleWebKit/537.36 (KHTML, like Gecko) Silk/112.3.1 like Chrome/112.0.5615.213 Safari/537.36",
			Tablet, "Android", "9", "Silk", "112"},
		{"Mozilla/5.0 (Unknown) Gecko/1 Thing/99999999", Other, "", "", "", ""},
	}
	for _, tc := range cases {
		a := Parse(tc.ua)
		want := analytics.Agent{Device: tc.device, OS: tc.os, OSVersion: tc.osv, Browser: tc.br, BrowserVersion: tc.brv}
		if a != want {
			t.Errorf("Parse(%q)\n got %+v\nwant %+v", tc.ua, a, want)
		}
	}
}

func TestParseBots(t *testing.T) {
	cases := []struct {
		ua, group, name string
	}{
		{"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; +https://openai.com/gptbot)", "ai", "GPTBot"},
		{"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko); compatible; ChatGPT-User/1.0; +https://openai.com/bot", "ai", "ChatGPT-User"},
		{"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; ClaudeBot/1.0; +claudebot@anthropic.com)", "ai", "ClaudeBot"},
		{"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; PerplexityBot/1.0; +https://perplexity.ai/perplexitybot)", "ai", "PerplexityBot"},
		{"CCBot/2.0 (https://commoncrawl.org/faq/)", "ai", "CCBot"},
		{"Mozilla/5.0 (Linux; Android 5.0) AppleWebKit/537.36 (KHTML, like Gecko) Mobile Safari/537.36 (compatible; Bytespider; spider-feedback@bytedance.com)", "ai", "Bytespider"},
		{"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", "search", "Googlebot"},
		{"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; bingbot/2.0; +http://www.bing.com/bingbot.htm) Chrome/116.0.1938.76 Safari/537.36", "search", "Bingbot"},
		{"Mozilla/5.0 (compatible; YandexBot/3.0; +http://yandex.com/bots)", "search", "YandexBot"},
		{"Mozilla/5.0 (compatible; AhrefsBot/7.0; +http://ahrefs.com/robot/)", "seo", "AhrefsBot"},
		{"Mozilla/5.0 (compatible; SemrushBot/7~bl; +http://www.semrush.com/bot.html)", "seo", "SemrushBot"},
		{"facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)", "social", "facebookexternalhit"},
		{"Twitterbot/1.0", "social", "Twitterbot"},
		{"Slackbot-LinkExpanding 1.0 (+https://api.slack.com/robots)", "social", "Slackbot"},
		{"WhatsApp/2.23.20.0 A", "social", "WhatsApp"},
		{"Mozilla/5.0+(compatible; UptimeRobot/2.0; http://www.uptimerobot.com/)", "monitor", "UptimeRobot"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/120.0.0.0 Safari/537.36", "other", "HeadlessChrome"},
		{"curl/8.5.0", "other", "curl"},
		{"python-requests/2.32.3", "other", "python-requests"},
		{"Go-http-client/2.0", "other", "Go-http-client"},
		{"", "other", OtherBot},
		{"   ", "other", OtherBot},
		{"Mozilla/5.0 (compatible; SomeNewCrawler/1.0)", "other", OtherBot},
		{"Mozilla/5.0 (compatible; Thing; +https://thing.example/about)", "other", OtherBot},
		{"Dalvik/2.1.0 (Linux; U; Android 11; Pixel 5 Build/RQ3A)", "other", OtherBot},
		{"MyApp/1.0", "other", OtherBot},
	}
	for _, tc := range cases {
		a := Parse(tc.ua)
		if !a.Bot || a.BotGroup != tc.group || a.BotName != tc.name || a.Device != Other {
			t.Errorf("Parse(%q) = %+v, want bot %s/%s", tc.ua, a, tc.group, tc.name)
		}
	}
}

func TestParseIgnoresCase(t *testing.T) {
	if a := Parse("MOZILLA/5.0 (COMPATIBLE; GPTBOT/1.0)"); a.BotName != "GPTBot" {
		t.Fatalf("upper-case UA = %+v", a)
	}
}

func TestParseReadsOnlyMaxInspect(t *testing.T) {
	ua := "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0 " + strings.Repeat("a", MaxInspect) + " GPTBot"
	if a := Parse(ua); a.Bot {
		t.Fatalf("a token past MaxInspect was read: %+v", a)
	}
}

func TestBotListIsWellFormed(t *testing.T) {
	if len(bots) < 50 {
		t.Fatalf("only %d tokens loaded", len(bots))
	}
	seen := map[string]bool{}
	for _, b := range bots {
		if seen[string(b.token)] {
			t.Errorf("token %q listed twice", b.token)
		}
		seen[string(b.token)] = true
		if !groups[b.group] || b.name == "" {
			t.Errorf("bad entry %+v", b)
		}
	}
	for _, bad := range []string{"x|a|b", "ai||b", "ai|A|", "ai|A|B", "ai|A"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("line %q accepted", bad)
				}
			}()
			mustParseBots(bad)
		}()
	}
}

func TestParserCache(t *testing.T) {
	p := New(2)
	uas := []string{"curl/1", "Twitterbot/1.0", "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0", "curl/1"}
	for range 3 {
		for _, ua := range uas {
			if got, want := p.Parse(ua), Parse(ua); got != want {
				t.Fatalf("cached %q = %+v, want %+v", ua, got, want)
			}
		}
	}
	if len(p.cur) > 2 || len(p.prev) > 2 {
		t.Fatalf("cache grew past its size: %d + %d", len(p.cur), len(p.prev))
	}
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/140.0.0.0 Safari/537.36"
	p.Parse(ua)
	if n := testing.AllocsPerRun(100, func() { p.Parse(ua) }); n != 0 {
		t.Fatalf("%v allocations on a cache hit", n)
	}
}

func TestParseDoesNotAllocate(t *testing.T) {
	ua := "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"
	if n := testing.AllocsPerRun(100, func() { Parse(ua) }); n != 0 {
		t.Fatalf("%v allocations per parse", n)
	}
}

var (
	devices = map[string]bool{Desktop: true, Mobile: true, Tablet: true, Other: true}
	names   = func() map[string]bool {
		m := map[string]bool{"": true, OtherBot: true}
		for _, b := range bots {
			m[b.name] = true
		}
		for _, r := range osRules {
			m[r.name] = true
		}
		for _, r := range browserRules {
			m[r.name] = true
		}
		return m
	}()
)

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"", "Mozilla/5.0", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_", "Mozilla/5.0 (Windows NT ",
		"mozilla/5.0 android 99999999999 chrome/1", "Mozilla/5.0 (iPhone; CPU iPhone OS ", "\xff\xfe",
		"Mozilla/5.0 Version/", "Mozilla/5.0 cubot bot",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, ua string) {
		a := Parse(ua)
		if !devices[a.Device] {
			t.Fatalf("device %q", a.Device)
		}
		for _, s := range []string{a.BotName, a.OS, a.Browser} {
			if !names[s] {
				t.Fatalf("name %q is not from the tables", s)
			}
		}
		if a.Bot != (a.BotName != "") || a.Bot && !groups[a.BotGroup] || !a.Bot && a.BotGroup != "" {
			t.Fatalf("inconsistent bot fields %+v", a)
		}
		for _, v := range []string{a.OSVersion, a.BrowserVersion} {
			if len(v) > 5 || !utf8.ValidString(v) {
				t.Fatalf("version %q", v)
			}
		}
	})
}

func BenchmarkParse(b *testing.B) {
	uas := []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1",
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		"curl/8.5.0",
	}
	b.Run("uncached", func(b *testing.B) {
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			Parse(uas[i%len(uas)])
			i++
		}
	})
	b.Run("cached", func(b *testing.B) {
		p := New(0)
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			p.Parse(uas[i%len(uas)])
			i++
		}
	})
}
