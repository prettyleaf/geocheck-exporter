// Package store keeps reports, state and changes in ClickHouse.
package store

import (
	"context"
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"geocheck-exporter/internal/report"
	"geocheck-exporter/internal/track"
)

//go:embed sql/schema.sql
var schema string

// Options configures the ClickHouse connection.
type Options struct {
	Addrs                        []string
	Database, Username, Password string
}

// Store is a ClickHouse connection pool bound to one database.
type Store struct {
	conn driver.Conn
	db   string
}

// Meta describes one report besides its observations.
type Meta struct {
	Time         time.Time
	Node         string
	ReportID     string
	AgentVersion string
	Expected     string
}

// NodeState is everything the hub remembers about a node.
type NodeState struct {
	LastReportID string
	Checks       map[track.Key]track.State
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Open connects, creates the database and applies the schema.
func Open(ctx context.Context, o Options) (*Store, error) {
	if !identifier.MatchString(o.Database) {
		return nil, fmt.Errorf("invalid database name %q", o.Database)
	}
	// The connection is made to "default": the target may not exist yet, and
	// every query names its database explicitly.
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr:        o.Addrs,
		Auth:        clickhouse.Auth{Database: "default", Username: o.Username, Password: o.Password},
		Compression: &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
		DialTimeout: 10 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("clickhouse: %w", err)
	}
	s := &Store{conn: conn, db: o.Database}
	if err := s.init(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init(ctx context.Context) error {
	if err := s.conn.Exec(ctx, "CREATE DATABASE IF NOT EXISTS "+s.db); err != nil {
		return fmt.Errorf("create database: %w", err)
	}
	for i, stmt := range statements(strings.ReplaceAll(schema, "{db}", s.db)) {
		if err := s.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("schema statement %d: %w", i+1, err)
		}
	}
	return nil
}

// statements splits the schema on semicolons after dropping comment lines.
func statements(sql string) []string {
	var clean []string
	for _, line := range strings.Split(sql, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			clean = append(clean, line)
		}
	}
	var out []string
	for _, stmt := range strings.Split(strings.Join(clean, "\n"), ";") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// Conn exposes the connection for tests.
func (s *Store) Conn() driver.Conn { return s.conn }

// Close releases the pool.
func (s *Store) Close() error { return s.conn.Close() }

// Ping reports whether ClickHouse answers.
func (s *Store) Ping(ctx context.Context) error { return s.conn.Ping(ctx) }

// Load reads the state of every node, so a restart neither forgets a pending
// change nor announces an old one again.
func (s *Store) Load(ctx context.Context) (map[string]*NodeState, error) {
	out := map[string]*NodeState{}
	node := func(name string) *NodeState {
		if out[name] == nil {
			out[name] = &NodeState{Checks: map[track.Key]track.State{}}
		}
		return out[name]
	}

	rows, err := s.conn.Query(ctx, `SELECT node, category, check_id, kind, family, name, value, detail, error,
		mismatch, since, last_seen, pending, pending_count FROM `+s.db+`.geo_state FINAL`)
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			name     string
			k        track.Key
			st       track.State
			mismatch uint8
		)
		if err := rows.Scan(&name, &k.Category, &k.ID, &k.Kind, &k.Family, &st.Name, &st.Value, &st.Detail, &st.Error,
			&mismatch, &st.Since, &st.LastSeen, &st.Pending, &st.PendingCount); err != nil {
			return nil, fmt.Errorf("load state: %w", err)
		}
		st.Mismatch = mismatch != 0
		node(name).Checks[k] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}

	ids, err := s.conn.Query(ctx, `SELECT node, argMax(report_id, ts) FROM `+s.db+`.geo_reports GROUP BY node`)
	if err != nil {
		return nil, fmt.Errorf("load last reports: %w", err)
	}
	defer ids.Close()
	for ids.Next() {
		var name, id string
		if err := ids.Scan(&name, &id); err != nil {
			return nil, fmt.Errorf("load last reports: %w", err)
		}
		node(name).LastReportID = id
	}
	return out, ids.Err()
}

// Save writes one processed report. The changes go last: if an earlier insert
// fails the agent's retry recomputes them, so none is lost or written twice.
func (s *Store) Save(ctx context.Context, m Meta, r *report.Report, obs []report.Observation, state map[track.Key]track.State, changes []track.Change) error {
	checks := make([][]any, 0, len(obs))
	states := make([][]any, 0, len(obs))
	for _, o := range obs {
		checks = append(checks, []any{m.Time, m.Node, o.Category, o.ID, o.Name, o.Kind, o.Family, o.Value, o.Detail, o.Error, float32(o.RTT)})
		k := track.KeyOf(o)
		st := state[k]
		states = append(states, []any{m.Node, k.Category, k.ID, k.Kind, k.Family, st.Name, st.Value, st.Detail, st.Error,
			flag(st.Mismatch), st.Since, st.LastSeen, st.Pending, st.PendingCount})
	}
	if err := s.insert(ctx, "geo_checks", checks); err != nil {
		return err
	}
	if err := s.insert(ctx, "geo_state", states); err != nil {
		return err
	}

	country, percent := r.Country()
	var (
		repType, flags = "", []string{}
		risk, score    uint8
		floor          float32
	)
	if r.Reputation != nil {
		repType, risk = r.Reputation.Type, clamp(r.Reputation.Risk)
		flags = append(flags, r.Reputation.Flags...)
	}
	if r.Path != nil {
		score, floor = clamp(r.Path.Score), float32(r.Path.FloorMS)
	}
	if err := s.insert(ctx, "geo_reports", [][]any{{m.Time, m.Node, m.ReportID, m.AgentVersion, r.Tool, uint32(max(r.DurationMS, 0)),
		r.Identity.IPv4, r.Identity.IPv6, r.Identity.ASN, r.Identity.ASName, r.Identity.Org, m.Expected, country, float32(percent),
		repType, risk, flags, r.Alerts(), score, floor}}); err != nil {
		return err
	}

	rows := make([][]any, 0, len(changes))
	for _, c := range changes {
		rows = append(rows, []any{m.Time, m.Node, c.Category, c.ID, c.Name, c.Kind, c.Family, c.Old, c.New, c.Detail, flag(c.Mismatch)})
	}
	return s.insert(ctx, "geo_changes", rows)
}

func (s *Store) insert(ctx context.Context, table string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	batch, err := s.conn.PrepareBatch(ctx, "INSERT INTO "+s.db+"."+table)
	if err != nil {
		return fmt.Errorf("insert %s: %w", table, err)
	}
	for _, row := range rows {
		if err := batch.Append(row...); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("insert %s: %w", table, err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("insert %s: %w", table, err)
	}
	return nil
}

func flag(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

func clamp(n int) uint8 { return uint8(min(max(n, 0), 255)) }
