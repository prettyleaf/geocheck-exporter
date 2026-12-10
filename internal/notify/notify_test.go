package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"geocheck-exporter/internal/report"
	"geocheck-exporter/internal/track"
)

func change(category, id, name, kind, family, old, new string, mismatch bool) track.Change {
	return track.Change{Key: track.Key{Category: category, ID: id, Kind: kind, Family: family}, Name: name, Old: old, New: new, Mismatch: mismatch}
}

func sample() Event {
	blocked := change(report.Access, "claude", "Claude", report.KindState, "", "available", "blocked", false)
	blocked.Detail = "Disallowed <ISP>"
	return Event{Node: "nl_1<b>", IP: "203.0.113.10", ASN: 64496, ASName: "EXAMPLE & CO", Expected: "NL", Changes: []track.Change{
		blocked,
		change(report.Services, "google", "Google", report.KindCountry, "ipv4", "NL", "RU", true),
		change(report.Services, "google", "Google", report.KindCountry, "ipv6", "NL", "RU", true),
		change(report.Services, "steam", "Steam", report.KindCountry, "ipv6", "NL", "DE", true),
		change(report.Services, "google_captcha", "Google Search captcha", report.KindBlocked, "ipv4", "yes", "no", false),
	}}
}

func TestRenderTelegram(t *testing.T) {
	want := `🌍 <b>nl_1&lt;b&gt;</b> · 🇳🇱 NL
<code>203.0.113.10</code> · AS64496 EXAMPLE &amp; CO

<b>Сервисы</b>
⚠️ Google: 🇳🇱 NL → 🇷🇺 RU
⚠️ Steam (IPv6): 🇳🇱 NL → 🇩🇪 DE
✅ Google Search captcha: да → нет

<b>Доступность</b>
⛔ Claude: доступен → заблокирован (Disallowed &lt;ISP&gt;)`
	if got := render(sample(), telegramStyle); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderStaysWithinLimits(t *testing.T) {
	e := sample()
	for i := range 300 {
		e.Changes = append(e.Changes, change(report.GeoIP, fmt.Sprint(i), strings.Repeat("&", 70), report.KindCountry, "ipv4", "NL", "RU", false))
	}
	for name, s := range map[string]style{"telegram": telegramStyle, "discord": discordStyle} {
		got := render(e, s)
		if n := utf8.RuneCountInString(got); n > s.limit {
			t.Errorf("%s: %d characters", name, n)
		}
		if !strings.Contains(got, "…и ещё ") {
			t.Errorf("%s: the cut is not mentioned", name)
		}
	}
}

func TestParseChat(t *testing.T) {
	for in, want := range map[string]Chat{
		"-1001234567890":    {ID: "-1001234567890"},
		"-1001234567890:42": {ID: "-1001234567890", Thread: 42},
		"-1001234567890:1":  {ID: "-1001234567890"},
		" @channel ":        {ID: "@channel"},
	} {
		if got, err := ParseChat(in); err != nil || got != want {
			t.Errorf("ParseChat(%q) = %+v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "abc", "@", "-100:x", "-100:0", "-100:"} {
		if _, err := ParseChat(in); err == nil {
			t.Errorf("ParseChat(%q) accepted", in)
		}
	}
}

// server records request bodies by path and answers with handler.
func server(t *testing.T, handler func(n int, w http.ResponseWriter)) (*httptest.Server, func(path string) []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	got := map[string][]map[string]any{}
	total := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		got[r.URL.Path] = append(got[r.URL.Path], body)
		total++
		handler(total, w)
	}))
	t.Cleanup(srv.Close)
	return srv, func(path string) []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), got[path]...)
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestDeliversEverywhereAndIntoTopics(t *testing.T) {
	srv, got := server(t, func(_ int, w http.ResponseWriter) { _, _ = w.Write([]byte(`{"ok":true}`)) })
	n, err := New(Options{TelegramToken: "1:SECRET", TelegramAPI: srv.URL + "/",
		TelegramChats: []Chat{{ID: "-1001", Thread: 42}, {ID: "77"}},
		DiscordURLs:   []string{srv.URL + "/discord"}, WebhookURLs: []string{srv.URL + "/hook"}}, quiet())
	if err != nil {
		t.Fatal(err)
	}
	for name, err := range n.Test(context.Background()) {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	tg := got("/bot1:SECRET/sendMessage")
	if len(tg) != 2 {
		t.Fatalf("telegram got %d messages, want 2", len(tg))
	}
	if tg[0]["chat_id"] != "-1001" || tg[0]["message_thread_id"] != float64(42) {
		t.Errorf("topic message = %v", tg[0])
	}
	if _, ok := tg[1]["message_thread_id"]; ok {
		t.Errorf("a chat without a topic got message_thread_id: %v", tg[1])
	}
	if d := got("/discord"); len(d) != 1 || !strings.Contains(d[0]["content"].(string), "**test-node**") {
		t.Errorf("discord = %v", d)
	}
	if h := got("/hook"); len(h) != 1 || h[0]["event"] != "geo_changed" {
		t.Errorf("webhook = %v", h)
	}
}

func TestRetriesTemporaryFailuresOnly(t *testing.T) {
	for _, tc := range []struct {
		status, want int
	}{{http.StatusBadGateway, 3}, {http.StatusTooManyRequests, 3}, {http.StatusBadRequest, 1}} {
		srv, got := server(t, func(n int, w http.ResponseWriter) {
			if n < 3 {
				w.WriteHeader(tc.status)
			}
		})
		n, err := New(Options{WebhookURLs: []string{srv.URL + "/hook"}}, quiet())
		if err != nil {
			t.Fatal(err)
		}
		n.backoff = time.Millisecond
		_ = n.deliver(context.Background(), n.dests[0], sample())
		if c := len(got("/hook")); c != tc.want {
			t.Errorf("status %d: %d attempts, want %d", tc.status, c, tc.want)
		}
	}
}

func TestErrorsDoNotLeakTheToken(t *testing.T) {
	n, err := New(Options{TelegramToken: "1:SECRET", TelegramAPI: "http://127.0.0.1:1", TelegramChats: []Chat{{ID: "77"}}}, quiet())
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range n.Test(context.Background()) {
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("err = %v", err)
		}
	}
}
