// Package notify announces changes to messengers and webhooks.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"geocheck-exporter/internal/report"
	"geocheck-exporter/internal/track"
)

// Options lists the destinations.
type Options struct {
	TelegramToken  string
	TelegramChats  []Chat
	TelegramAPI    string
	TelegramSilent bool
	DiscordURLs    []string
	WebhookURLs    []string
	WebhookToken   string
	// Proxy (http:// or socks5://) is used for Telegram and Discord only.
	Proxy string
}

// Chat is a Telegram destination. Thread 0 means no topic.
type Chat struct {
	ID     string
	Thread int64
}

// ParseChat reads "chat" or "chat:thread": -1001234567890:42, @channel, 12345.
func ParseChat(s string) (Chat, error) {
	id, thread, topic := strings.Cut(strings.TrimSpace(s), ":")
	c := Chat{ID: strings.TrimSpace(id)}
	if _, err := strconv.ParseInt(c.ID, 10, 64); err != nil && (len(c.ID) < 2 || c.ID[0] != '@') {
		return c, fmt.Errorf("telegram chat %q: want a numeric id or @name", s)
	}
	if topic {
		n, err := strconv.ParseInt(strings.TrimSpace(thread), 10, 64)
		if err != nil || n <= 0 {
			return c, fmt.Errorf("telegram chat %q: the topic must be a positive number", s)
		}
		// "General" is topic 1 in links, but the Bot API rejects that id:
		// messages reach it without one.
		if n != 1 {
			c.Thread = n
		}
	}
	return c, nil
}

// destination is one place messages go to.
type destination struct {
	name  string // safe to log
	queue chan Event
	build func(Event) (*http.Request, error)
	http  *http.Client
	// secrets are cut out of error texts, which quote the request URL.
	secrets []string
}

// Notifier delivers events to every destination independently, so a dead
// webhook does not hold up Telegram.
type Notifier struct {
	dests   []*destination
	log     *slog.Logger
	backoff time.Duration
}

// New validates the options and builds the destinations.
func New(o Options, log *slog.Logger) (*Notifier, error) {
	n := &Notifier{log: log, backoff: 5 * time.Second}
	direct := &http.Client{Timeout: 20 * time.Second}
	proxied := direct
	if o.Proxy != "" {
		u, err := url.Parse(o.Proxy)
		if err != nil || u.Host == "" {
			return nil, errors.New("NOTIFY_PROXY must look like socks5://host:port or http://host:port")
		}
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = http.ProxyURL(u)
		proxied = &http.Client{Timeout: 20 * time.Second, Transport: t}
	}
	add := func(d *destination) {
		d.queue = make(chan Event, 100)
		n.dests = append(n.dests, d)
	}

	if len(o.TelegramChats) > 0 && o.TelegramToken == "" {
		return nil, errors.New("TELEGRAM_CHATS is set but TELEGRAM_BOT_TOKEN is empty")
	}
	for _, chat := range o.TelegramChats {
		name := "telegram " + chat.ID
		if chat.Thread != 0 {
			name += ":" + strconv.FormatInt(chat.Thread, 10)
		}
		endpoint := strings.TrimRight(o.TelegramAPI, "/") + "/bot" + o.TelegramToken + "/sendMessage"
		add(&destination{name: name, http: proxied, secrets: []string{o.TelegramToken}, build: func(e Event) (*http.Request, error) {
			body := map[string]any{
				"chat_id":              chat.ID,
				"text":                 render(e, telegramStyle),
				"parse_mode":           "HTML",
				"link_preview_options": map[string]any{"is_disabled": true},
				"disable_notification": o.TelegramSilent,
			}
			if chat.Thread != 0 {
				body["message_thread_id"] = chat.Thread
			}
			return post(endpoint, body)
		}})
	}
	for i, endpoint := range o.DiscordURLs {
		add(&destination{name: fmt.Sprintf("discord #%d", i+1), http: proxied, secrets: []string{endpoint}, build: func(e Event) (*http.Request, error) {
			return post(endpoint, map[string]any{
				"content":          render(e, discordStyle),
				"allowed_mentions": map[string]any{"parse": []string{}},
			})
		}})
	}
	for i, endpoint := range o.WebhookURLs {
		add(&destination{name: fmt.Sprintf("webhook #%d", i+1), http: direct, secrets: []string{endpoint, o.WebhookToken}, build: func(e Event) (*http.Request, error) {
			req, err := post(endpoint, payload(e))
			if err == nil && o.WebhookToken != "" {
				req.Header.Set("Authorization", "Bearer "+o.WebhookToken)
			}
			return req, err
		}})
	}
	return n, nil
}

// Names lists the destinations.
func (n *Notifier) Names() []string {
	out := make([]string, 0, len(n.dests))
	for _, d := range n.dests {
		out = append(out, d.name)
	}
	return out
}

// Notify queues an event everywhere and never blocks.
func (n *Notifier) Notify(e Event) {
	for _, d := range n.dests {
		select {
		case d.queue <- e:
		default:
			n.log.Error("notification dropped, queue is full", "to", d.name, "node", e.Node)
		}
	}
}

// Run delivers queued events until ctx is cancelled.
func (n *Notifier) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, d := range n.dests {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case e := <-d.queue:
					if err := n.deliver(ctx, d, e); err != nil {
						n.log.Error("notification failed", "to", d.name, "node", e.Node, "err", err)
					}
				}
			}
		})
	}
	wg.Wait()
}

// Test sends a sample message everywhere once and reports every result.
func (n *Notifier) Test(ctx context.Context) map[string]error {
	e := Event{Time: time.Now().UTC(), Node: "test-node", IP: "203.0.113.10", ASN: 64496, ASName: "EXAMPLE-AS", Expected: "NL",
		Changes: []track.Change{{
			Key:  track.Key{Category: report.Services, ID: "google", Kind: report.KindCountry, Family: "ipv4"},
			Name: "Google", Old: "NL", New: "DE", Mismatch: true,
		}}}
	out := map[string]error{}
	for _, d := range n.dests {
		_, err := d.send(ctx, e)
		out[d.name] = err
	}
	return out
}

const attempts = 6

func (n *Notifier) deliver(ctx context.Context, d *destination, e Event) error {
	delay := n.backoff
	for attempt := 1; ; attempt++ {
		wait, err := d.send(ctx, e)
		if err == nil || wait < 0 || attempt == attempts {
			return err
		}
		wait = max(wait, delay)
		delay *= 2
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// send makes one attempt. wait is how long the server asked to hold off, or
// negative when trying again is pointless.
func (d *destination) send(ctx context.Context, e Event) (wait time.Duration, err error) {
	req, err := d.build(e)
	if err != nil {
		return -1, d.redact(err)
	}
	resp, err := d.http.Do(req.WithContext(ctx))
	if err != nil {
		return 0, d.redact(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return 0, nil
	}
	// Telegram nests retry_after and explains itself in "description",
	// Discord keeps retry_after and "message" at the top level.
	var answer struct {
		Description string  `json:"description"`
		Message     string  `json:"message"`
		RetryAfter  float64 `json:"retry_after"`
		Parameters  struct {
			RetryAfter float64 `json:"retry_after"`
		} `json:"parameters"`
	}
	_ = json.Unmarshal(raw, &answer)
	err = d.redact(fmt.Errorf("%s %s", resp.Status, answer.Description+answer.Message))
	if resp.StatusCode == http.StatusTooManyRequests {
		seconds := min(max(answer.RetryAfter, answer.Parameters.RetryAfter), 300)
		return time.Duration(seconds * float64(time.Second)), err
	}
	if resp.StatusCode < 500 {
		return -1, err
	}
	return 0, err
}

func (d *destination) redact(err error) error {
	text := err.Error()
	for _, s := range d.secrets {
		if s != "" {
			text = strings.ReplaceAll(text, s, "***")
		}
	}
	return errors.New(strings.TrimSpace(text))
}

func post(endpoint string, body any) (*http.Request, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// payload is the generic webhook document.
func payload(e Event) map[string]any {
	changes := make([]map[string]any, 0, len(e.Changes))
	for _, c := range e.Changes {
		changes = append(changes, map[string]any{
			"category": c.Category, "id": c.ID, "name": c.Name, "kind": c.Kind, "family": c.Family,
			"old": c.Old, "new": c.New, "detail": c.Detail, "mismatch": c.Mismatch,
		})
	}
	return map[string]any{
		"event": "geo_changed", "time": e.Time.Format(time.RFC3339), "node": e.Node, "ip": e.IP,
		"asn": e.ASN, "as_name": e.ASName, "expected_region": e.Expected, "changes": changes,
	}
}
