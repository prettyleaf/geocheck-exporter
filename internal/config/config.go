// Package config loads settings from the environment. A value that cannot be
// parsed is an error rather than a silent default.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"geocheck-exporter/internal/agent"
	"geocheck-exporter/internal/hub"
	"geocheck-exporter/internal/notify"
	"geocheck-exporter/internal/report"
	"geocheck-exporter/internal/store"
)

// defaultCategories are announced unless NOTIFY_CATEGORIES says otherwise:
// what users notice, without the noise of GeoIP databases and routing.
const defaultCategories = "services,access,identity,consensus"

// Hub is the configuration of the hub command.
type Hub struct {
	Addr       string
	Hub        hub.Options
	ClickHouse store.Options
	Notify     notify.Options
}

// LoadHub reads the hub configuration.
func LoadHub() (Hub, error) {
	var e env
	c := Hub{
		Addr: e.str("HUB_ADDR", ":9103"),
		Hub: hub.Options{
			Token:         e.str("HUB_TOKEN", ""),
			Confirmations: e.integer("CONFIRMATIONS", 2, 1, 10),
			Recheck:       e.duration("RECHECK_INTERVAL", 10*time.Minute, time.Minute),
			Categories:    map[string]bool{},
		},
		ClickHouse: store.Options{
			Addrs:    e.list("CLICKHOUSE_ADDR", "clickhouse:9000"),
			Database: e.str("CLICKHOUSE_DB", "remnawave"),
			Username: e.str("CLICKHOUSE_USER", "default"),
			Password: e.str("CLICKHOUSE_PASSWORD", ""),
		},
	}
	if len(c.Hub.Token) < 16 {
		e.fail(errors.New("HUB_TOKEN must be at least 16 characters: openssl rand -hex 32"))
	}
	for _, name := range e.list("NOTIFY_CATEGORIES", defaultCategories) {
		if !slices.Contains(report.Categories, name) {
			e.fail(fmt.Errorf("NOTIFY_CATEGORIES: unknown category %q, known: %s", name, strings.Join(report.Categories, ", ")))
		}
		c.Hub.Categories[name] = true
	}
	c.Notify = e.notify()
	return c, e.err()
}

// LoadNotify reads only the destinations, for the notify-test command.
func LoadNotify() (notify.Options, error) {
	var e env
	o := e.notify()
	return o, e.err()
}

// LoadAgent reads the agent configuration.
func LoadAgent() (agent.Options, error) {
	var e env
	host, _ := os.Hostname()
	o := agent.Options{
		HubURL:   strings.TrimRight(e.str("HUB_URL", ""), "/"),
		Token:    e.str("HUB_TOKEN", ""),
		Node:     e.str("NODE_NAME", host),
		Expected: strings.ToUpper(e.str("EXPECTED_REGION", "")),
		Interval: e.duration("CHECK_INTERVAL", time.Hour, 5*time.Minute),
		Binary:   e.str("GEOCHECK_BIN", "geocheck"),
		Args:     strings.Fields(e.str("GEOCHECK_ARGS", "")),
	}
	e.url("HUB_URL", o.HubURL)
	if o.Token == "" {
		e.fail(errors.New("HUB_TOKEN is empty"))
	}
	if o.Node == "" {
		e.fail(errors.New("NODE_NAME is empty"))
	}
	if o.Expected != "" && len(o.Expected) != 2 {
		e.fail(fmt.Errorf("EXPECTED_REGION %q: want a two-letter country code", o.Expected))
	}
	return o, e.err()
}

type env struct{ errs []error }

func (e *env) fail(err error) { e.errs = append(e.errs, err) }
func (e *env) err() error     { return errors.Join(e.errs...) }

func (e *env) notify() notify.Options {
	o := notify.Options{
		TelegramToken:  e.str("TELEGRAM_BOT_TOKEN", ""),
		TelegramAPI:    e.str("TELEGRAM_API_URL", "https://api.telegram.org"),
		TelegramSilent: e.boolean("TELEGRAM_SILENT"),
		DiscordURLs:    e.list("DISCORD_WEBHOOK_URLS", ""),
		WebhookURLs:    e.list("WEBHOOK_URLS", ""),
		WebhookToken:   e.str("WEBHOOK_TOKEN", ""),
		Proxy:          e.str("NOTIFY_PROXY", ""),
	}
	e.url("TELEGRAM_API_URL", o.TelegramAPI)
	for _, u := range o.DiscordURLs {
		e.url("DISCORD_WEBHOOK_URLS", u)
	}
	for _, u := range o.WebhookURLs {
		e.url("WEBHOOK_URLS", u)
	}
	for _, s := range e.list("TELEGRAM_CHATS", "") {
		chat, err := notify.ParseChat(s)
		if err != nil {
			e.fail(fmt.Errorf("TELEGRAM_CHATS: %w", err))
			continue
		}
		o.TelegramChats = append(o.TelegramChats, chat)
	}
	return o
}

// url does not quote the value: a webhook address is a secret.
func (e *env) url(key, value string) {
	if u, err := url.Parse(value); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		e.fail(fmt.Errorf("%s must be an http:// or https:// address", key))
	}
}

func (e *env) str(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func (e *env) list(key, def string) []string {
	var out []string
	for _, part := range strings.Split(e.str(key, def), ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func (e *env) integer(key string, def, lo, hi int) int {
	n, err := strconv.Atoi(e.str(key, strconv.Itoa(def)))
	if err != nil || n < lo || n > hi {
		e.fail(fmt.Errorf("%s must be a number from %d to %d", key, lo, hi))
	}
	return n
}

func (e *env) boolean(key string) bool {
	v, err := strconv.ParseBool(e.str(key, "false"))
	if err != nil {
		e.fail(fmt.Errorf("%s must be true or false", key))
	}
	return v
}

func (e *env) duration(key string, def, lo time.Duration) time.Duration {
	d, err := time.ParseDuration(e.str(key, def.String()))
	if err != nil || d < lo {
		e.fail(fmt.Errorf("%s must be a duration of at least %s, like 30m or 1h", key, lo))
	}
	return d
}
