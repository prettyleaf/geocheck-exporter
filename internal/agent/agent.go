// Package agent runs geocheck on a node and delivers the result to the hub.
package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"geocheck-exporter/internal/hub"
	"geocheck-exporter/internal/report"
)

// runTimeout bounds one geocheck run; a normal one takes well under a minute.
const runTimeout = 5 * time.Minute

// retryInterval replaces the regular one after a failed run.
const retryInterval = 10 * time.Minute

// Options configures the agent.
type Options struct {
	HubURL   string
	Token    string
	Node     string
	Expected string
	Interval time.Duration
	Binary   string
	Args     []string
	Version  string
}

// Agent measures on an interval.
type Agent struct {
	opt  Options
	http *http.Client
	log  *slog.Logger
	// backoff is the first delay between delivery attempts.
	backoff time.Duration
}

// New builds an Agent.
func New(opt Options, log *slog.Logger) *Agent {
	return &Agent{opt: opt, log: log, backoff: 5 * time.Second, http: &http.Client{
		Timeout: 30 * time.Second,
		// A redirect would turn the POST into a GET and hide a wrong HUB_URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Run measures until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) {
	for {
		next := a.opt.Interval
		reply, err := a.Once(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// Do not sit out a whole interval, e.g. when the network was not up yet.
			next = min(next, retryInterval)
			a.log.Error("report failed", "err", err)
		} else if early := time.Duration(reply.RecheckSeconds) * time.Second; early > 0 && early < next {
			next = early
		}
		// ±10%, so a fleet deployed at once does not stay in step.
		next += time.Duration((mrand.Float64() - 0.5) * 0.2 * float64(next))
		a.log.Info("next check", "in", next.Round(time.Second).String())
		if !sleep(ctx, next) {
			return
		}
	}
}

// Once measures and delivers a single report.
func (a *Agent) Once(ctx context.Context) (hub.Reply, error) {
	raw, err := a.measure(ctx)
	if err != nil {
		return hub.Reply{}, err
	}
	body, err := json.Marshal(hub.Submission{ID: rand.Text(), Node: a.opt.Node, Expected: a.opt.Expected,
		AgentVersion: a.opt.Version, Report: raw})
	if err != nil {
		return hub.Reply{}, err
	}
	return a.deliver(ctx, body)
}

func (a *Agent) measure(ctx context.Context) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.opt.Binary, append([]string{"--json", "--quiet"}, a.opt.Args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("geocheck: %w: %s", err, tail(stderr.String()))
	}
	// Validated here so that a broken setup shows up in the node's own log.
	if _, err := report.Parse(stdout.Bytes()); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(stdout.Bytes()), nil
}

// deliver retries for about ten minutes; after that the measurement is stale
// and the next one replaces it.
func (a *Agent) deliver(ctx context.Context, body []byte) (hub.Reply, error) {
	delay := a.backoff
	for attempt := 1; ; attempt++ {
		reply, retry, err := a.post(ctx, body)
		if err == nil || !retry || attempt == 8 {
			return reply, err
		}
		a.log.Warn("hub unavailable", "err", err, "retry_in", delay.String())
		if !sleep(ctx, delay) {
			return hub.Reply{}, ctx.Err()
		}
		delay *= 2
	}
}

func (a *Agent) post(ctx context.Context, body []byte) (reply hub.Reply, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.opt.HubURL+"/api/v1/reports", bytes.NewReader(body))
	if err != nil {
		return reply, false, err
	}
	req.Header.Set("Authorization", "Bearer "+a.opt.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return reply, true, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return reply, true, err
	}
	if resp.StatusCode != http.StatusOK {
		retry = resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
		return reply, retry, fmt.Errorf("hub answered %s: %s", resp.Status, tail(string(raw)))
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return reply, false, errors.New("HUB_URL does not point at a geocheck-exporter hub")
	}
	return reply, false, nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		s = "…" + strings.ToValidUTF8(s[len(s)-300:], "")
	}
	return s
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
