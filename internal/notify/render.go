package notify

import (
	"fmt"
	"html"
	"strings"
	"time"
	"unicode/utf8"

	"geocheck-exporter/internal/report"
	"geocheck-exporter/internal/track"
)

// Event is one node's confirmed changes from one report.
type Event struct {
	Time     time.Time
	Node     string
	IP       string
	ASN      uint32
	ASName   string
	Expected string
	Changes  []track.Change
}

// style is how a messenger spells emphasis, and how much text it takes.
type style struct {
	bold, code func(string) string // both escape their argument
	esc        func(string) string
	limit      int
}

var telegramStyle = style{
	bold:  func(s string) string { return "<b>" + html.EscapeString(s) + "</b>" },
	code:  func(s string) string { return "<code>" + html.EscapeString(s) + "</code>" },
	esc:   html.EscapeString,
	limit: 4000,
}

var markdownEscaper = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`, "<", `\<`, "[", `\[`)

var discordStyle = style{
	bold:  func(s string) string { return "**" + markdownEscaper.Replace(s) + "**" },
	code:  func(s string) string { return "`" + strings.ReplaceAll(s, "`", "'") + "`" },
	esc:   markdownEscaper.Replace,
	limit: 1900,
}

var titles = map[string]string{
	report.Services:   "Сервисы",
	report.Access:     "Доступность",
	report.Identity:   "Адрес",
	report.Consensus:  "Общая геолокация",
	report.GeoIP:      "Базы GeoIP",
	report.CDN:        "CDN",
	report.AI:         "API нейросетей",
	report.Reputation: "Репутация",
	report.Portal:     "Проверки связи ОС",
	report.Path:       "Маршруты",
}

// render builds the message text, dropping whole lines that do not fit.
func render(e Event, s style) string {
	var b strings.Builder
	b.WriteString("🌍 " + s.bold(e.Node))
	if e.Expected != "" {
		b.WriteString(" · " + country(e.Expected, s))
	}
	b.WriteString("\n" + s.code(e.IP))
	if e.ASN != 0 {
		b.WriteString(" · " + s.esc(strings.TrimSpace(fmt.Sprintf("AS%d %s", e.ASN, short(e.ASName)))))
	}
	b.WriteString("\n")

	size, left := utf8.RuneCountInString(b.String()), 0
	for _, category := range report.Categories {
		heading := "\n" + s.bold(titles[category]) + "\n"
		for _, l := range lines(e.Changes, category, s) {
			text := heading + l + "\n"
			// 40 characters are kept for the "…and N more" line.
			if n := utf8.RuneCountInString(text); size+n <= s.limit-40 {
				b.WriteString(text)
				size += n
				heading = ""
			} else {
				left++
			}
		}
	}
	if left > 0 {
		fmt.Fprintf(&b, "\n…и ещё %d", left)
	}
	return strings.TrimSpace(b.String())
}

// lines renders a category, folding the same change over IPv4 and IPv6 into one.
func lines(changes []track.Change, category string, s style) []string {
	type fold struct{ id, kind, old, new string }
	families := map[fold]int{}
	key := func(c track.Change) fold { return fold{c.ID, c.Kind, c.Old, c.New} }
	for _, c := range changes {
		if c.Category == category {
			families[key(c)]++
		}
	}
	var out []string
	for _, c := range changes {
		n := families[key(c)]
		if c.Category != category || n == 0 {
			continue
		}
		families[key(c)] = 0 // rendered
		name := s.esc(c.Name)
		if n == 1 && c.Family == "ipv6" {
			name += " (IPv6)"
		}
		line := fmt.Sprintf("%s %s: %s → %s", marker(c), name, value(c.Kind, c.Old, s), value(c.Kind, c.New, s))
		if c.Detail != "" {
			line += " (" + s.esc(short(c.Detail)) + ")"
		}
		out = append(out, line)
	}
	return out
}

// marker says whether the change is bad news.
func marker(c track.Change) string {
	switch c.Kind {
	case report.KindCountry:
		switch {
		case c.Mismatch:
			return "⚠️"
		case c.OldMismatch:
			return "✅"
		}
	case report.KindAvailability:
		return map[string]string{"yes": "✅", "no": "⛔"}[c.New]
	case report.KindBlocked:
		return map[string]string{"yes": "⛔", "no": "✅"}[c.New]
	case report.KindState:
		switch c.New {
		case "available", "reachable", "ok", "direct":
			return "✅"
		case "restricted", "altered", "portal", "detour":
			return "⚠️"
		case "blocked", "unreachable", "intercepted":
			return "⛔"
		}
	}
	return "🔹"
}

var words = map[string]string{
	"yes": "да", "no": "нет",
	"available": "доступен", "restricted": "ограничен", "blocked": "заблокирован",
	"reachable": "доступен", "unreachable": "недоступен",
	"direct": "напрямую", "peered": "региональный", "transit": "транзит", "detour": "крюк", "intercepted": "перехват",
	"portal": "портал", "altered": "ответ подменён",
}

func value(kind, v string, s style) string {
	switch kind {
	case report.KindCountry:
		return country(v, s)
	case report.KindAvailability, report.KindBlocked, report.KindState:
		if w := words[v]; w != "" {
			return w
		}
	}
	return s.esc(short(v))
}

// country prefixes a code with its flag.
func country(code string, s style) string {
	if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
		return s.esc(short(code))
	}
	const a = 0x1F1E6 // regional indicator A
	return string([]rune{a + rune(code[0]-'A'), a + rune(code[1]-'A')}) + " " + code
}

func short(s string) string {
	if r := []rune(s); len(r) > 80 {
		return string(r[:79]) + "…"
	}
	return s
}
