// Package hub receives reports from the agents, stores them and announces
// confirmed changes.
package hub

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"geocheck-exporter/internal/notify"
	"geocheck-exporter/internal/report"
	"geocheck-exporter/internal/store"
	"geocheck-exporter/internal/track"
)

// maxBody is far above a real report (tens of kilobytes).
const maxBody = 4 << 20

// Submission is what an agent posts to /api/v1/reports.
type Submission struct {
	// ID is unique per measurement, so a retried delivery is not counted twice.
	ID           string          `json:"id"`
	Node         string          `json:"node"`
	Expected     string          `json:"expected_region,omitempty"`
	AgentVersion string          `json:"agent_version,omitempty"`
	Report       json.RawMessage `json:"report"`
}

// Reply tells the agent what happened.
type Reply struct {
	// RecheckSeconds asks for an early next report, to confirm or reject a
	// change that has been seen only once.
	RecheckSeconds int `json:"recheck_seconds,omitempty"`
}

// Store is what the hub needs from the database.
type Store interface {
	Load(ctx context.Context) (map[string]*store.NodeState, error)
	Save(ctx context.Context, m store.Meta, r *report.Report, obs []report.Observation, state map[track.Key]track.State, changes []track.Change) error
	Ping(ctx context.Context) error
}

// Notifier announces confirmed changes.
type Notifier interface {
	Notify(e notify.Event)
}

// Options configures the hub.
type Options struct {
	Token         string
	Confirmations int
	Recheck       time.Duration
	// Now is the clock; nil means the real one.
	Now func() time.Time
	// Categories are the ones worth a message; the rest is only stored.
	Categories map[string]bool
}

// Hub is the HTTP side of the service.
type Hub struct {
	opt    Options
	store  Store
	notify Notifier
	log    *slog.Logger

	// One lock for everything: a fleet sends a few reports a minute at most.
	mu    sync.Mutex
	nodes map[string]*store.NodeState
}

// New loads the known state and returns a ready hub.
func New(ctx context.Context, opt Options, st Store, n Notifier, log *slog.Logger) (*Hub, error) {
	nodes, err := st.Load(ctx)
	if err != nil {
		return nil, err
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Hub{opt: opt, store: st, notify: n, log: log, nodes: nodes}, nil
}

// Handler returns the HTTP routes.
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/reports", h.handleReport)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := h.store.Ping(ctx); err != nil {
			http.Error(w, "clickhouse unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

func (h *Hub) handleReport(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	var sub Submission
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&sub); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := sub.normalize(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rep, err := report.Parse(sub.Report)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reply, err := h.ingest(r.Context(), sub, rep)
	if err != nil {
		h.log.Error("report not stored", "node", sub.Node, "err", err)
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

func (h *Hub) authorized(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	got, want := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(h.opt.Token))
	return ok && h.opt.Token != "" && subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

var region = regexp.MustCompile(`^[A-Z]{2}$`)

func (s *Submission) normalize() error {
	s.Node = strings.TrimSpace(s.Node)
	s.Expected = strings.ToUpper(strings.TrimSpace(s.Expected))
	switch {
	case s.Node == "" || utf8.RuneCountInString(s.Node) > 64 || strings.ContainsFunc(s.Node, unicode.IsControl):
		return errors.New("node must be 1-64 printable characters")
	case s.ID == "" || len(s.ID) > 64:
		return errors.New("id must be 1-64 characters")
	case s.Expected != "" && !region.MatchString(s.Expected):
		return errors.New("expected_region must be a two-letter country code")
	}
	return nil
}

func (h *Hub) ingest(ctx context.Context, sub Submission, rep *report.Report) (Reply, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	node := h.nodes[sub.Node]
	if node == nil {
		node = &store.NodeState{}
	}
	if node.LastReportID == sub.ID {
		return h.reply(node), nil // a retry of something already stored
	}

	expected := sub.Expected
	if expected == "" {
		expected, _ = rep.Country()
	}
	now := h.opt.Now().UTC().Truncate(time.Millisecond)
	obs := rep.Observations()
	next, changes := track.Apply(node.Checks, obs, expected, now, h.opt.Confirmations)

	meta := store.Meta{Time: now, Node: sub.Node, ReportID: sub.ID, AgentVersion: sub.AgentVersion, Expected: expected}
	if err := h.store.Save(ctx, meta, rep, obs, next, changes); err != nil {
		return Reply{}, err
	}
	node = &store.NodeState{LastReportID: sub.ID, Checks: next}
	h.nodes[sub.Node] = node
	h.log.Info("report stored", "node", sub.Node, "checks", len(obs), "changes", len(changes))

	var announce []track.Change
	for _, c := range changes {
		if h.opt.Categories[c.Category] {
			announce = append(announce, c)
		}
	}
	if len(announce) > 0 {
		ip := rep.Identity.IPv4
		if ip == "" {
			ip = rep.Identity.IPv6
		}
		h.notify.Notify(notify.Event{Time: now, Node: sub.Node, IP: ip, ASN: rep.Identity.ASN,
			ASName: rep.Identity.ASName, Expected: expected, Changes: announce})
	}
	return h.reply(node), nil
}

func (h *Hub) reply(node *store.NodeState) Reply {
	for k, s := range node.Checks {
		if s.Pending != "" && h.opt.Categories[k.Category] {
			return Reply{RecheckSeconds: int(h.opt.Recheck.Seconds())}
		}
	}
	return Reply{}
}
