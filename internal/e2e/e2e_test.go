// Package e2e runs a fleet's week through the real HTTP handler into a real
// ClickHouse, then executes every query of the dashboard.
//
//	CLICKHOUSE_TEST_ADDR=127.0.0.1:9000 go test ./internal/e2e/
//
// It drops and refills the database CLICKHOUSE_TEST_DB, geocheck_e2e by default.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"geocheck-exporter/internal/hub"
	"geocheck-exporter/internal/notify"
	"geocheck-exporter/internal/store"
)

const (
	token = "0123456789abcdef"
	step  = 3 * time.Hour
	steps = 7 * 8 // a week
)

type recorder struct{ events []notify.Event }

func (r *recorder) Notify(e notify.Event) { r.events = append(r.events, e) }

// override replaces one service's country from a given step on.
type override struct {
	from, to int
	service  string
	country  string
}

type node struct {
	name, country, ip string
	overrides         []override
	claude            string // state after step 30
}

var fleet = []node{
	{"de-fra-1", "DE", "198.51.100.11", nil, "available"},
	{"fi-hel-1", "FI", "198.51.100.12", []override{{20, steps, "google", "RU"}, {20, steps, "youtube", "RU"}, {24, steps, "steam", "RU"}}, "available"},
	{"kz-ala-1", "KZ", "198.51.100.13", []override{{0, 30, "netflix", "RU"}}, "blocked"},
	{"nl-ams-1", "NL", "198.51.100.14", []override{{10, 11, "google", "DE"}}, "available"}, // a blip: never confirmed
	{"pl-waw-1", "PL", "198.51.100.15", []override{{40, steps, "tiktok", "DE"}}, "available"},
	{"se-sto-1", "SE", "198.51.100.16", nil, "restricted"},
	{"tr-ist-1", "TR", "198.51.100.17", []override{{5, 25, "google", "RU"}, {0, steps, "bing", "US"}}, "blocked"},
	{"us-nyc-1", "US", "198.51.100.18", nil, "available"},
}

// document is the geocheck demo report moved to a node at a step.
func document(t *testing.T, demo string, n node, i int) json.RawMessage {
	t.Helper()
	raw := strings.ReplaceAll(demo, `"NL"`, `"`+n.country+`"`)
	raw = strings.ReplaceAll(raw, "198.51.100.34", n.ip)
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	for _, c := range doc["geo"].(map[string]any)["services"].([]any) {
		check := c.(map[string]any)
		if check["kind"] != "country" {
			continue
		}
		country := n.country // the demo has a few services disagree on its own
		for _, o := range n.overrides {
			if check["id"] == o.service && i >= o.from && i < o.to {
				country = o.country
			}
		}
		for _, family := range []string{"ipv4", "ipv6"} {
			if check[family] != nil {
				check[family] = map[string]any{"value": country}
			}
		}
	}
	for _, c := range doc["stash_checks"].([]any) {
		check := c.(map[string]any)
		if check["id"] == "claude_access" {
			check["state"] = "available"
			if i >= 30 {
				check["state"] = n.claude
			}
			if check["state"] == "available" {
				delete(check, "detail")
			}
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWeekOfReports(t *testing.T) {
	addr := os.Getenv("CLICKHOUSE_TEST_ADDR")
	if addr == "" {
		t.Skip("set CLICKHOUSE_TEST_ADDR to run the ClickHouse end-to-end test")
	}
	db := os.Getenv("CLICKHOUSE_TEST_DB")
	if db == "" {
		db = "geocheck_e2e"
	}
	ctx := context.Background()
	opt := store.Options{Addrs: []string{addr}, Database: db, Username: "default", Password: os.Getenv("CLICKHOUSE_TEST_PASSWORD")}
	open := func() *store.Store {
		t.Helper()
		st, err := store.Open(ctx, opt)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	if err := st.Conn().Exec(ctx, "DROP DATABASE "+db+" SYNC"); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	st = open()
	defer func() { _ = st.Close() }()

	demo, err := os.ReadFile("../report/testdata/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	clock := time.Now().Add(-step*(steps-1) - time.Minute)
	start := func() *hub.Hub {
		t.Helper()
		h, err := hub.New(ctx, hub.Options{Token: token, Confirmations: 2, Recheck: 10 * time.Minute,
			Categories: map[string]bool{"services": true, "access": true}, Now: func() time.Time { return clock },
		}, st, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := start()
	for i := range steps {
		if i == 21 {
			// Restart right between the first and the second sighting of fi-hel-1
			// moving to RU: the pending change must survive it.
			h = start()
		}
		for _, n := range fleet {
			body, err := json.Marshal(hub.Submission{ID: fmt.Sprintf("%s-%d", n.name, i), Node: n.name, Expected: n.country,
				AgentVersion: "e2e", Report: document(t, string(demo), n, i)})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/api/v1/reports", strings.NewReader(string(body)))
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			h.Handler().ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("%s step %d: %d %s", n.name, i, w.Code, w.Body)
			}
		}
		clock = clock.Add(step)
	}

	// Google and YouTube move together; everything else is one event each.
	got := map[string]int{}
	for _, e := range rec.events {
		got[e.Node]++
	}
	want := map[string]int{"fi-hel-1": 2, "kz-ala-1": 1, "pl-waw-1": 1, "se-sto-1": 1, "tr-ist-1": 3}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("events by node = %v, want %v", got, want)
	}
	if e := rec.events[0]; e.Node != "tr-ist-1" || len(e.Changes) != 2 || e.Changes[0].New != "RU" {
		t.Errorf("first event = %+v", e)
	}

	var nodes, off, blips uint64
	row := st.Conn().QueryRow(ctx, fmt.Sprintf(`SELECT (SELECT count() FROM %[1]s.v_geo_nodes),
		(SELECT uniqExact(node, check_id) FROM %[1]s.v_geo_current WHERE mismatch = 1),
		(SELECT count() FROM %[1]s.geo_changes WHERE node = 'nl-ams-1' AND check_id = 'google')`, db))
	if err := row.Scan(&nodes, &off, &blips); err != nil {
		t.Fatal(err)
	}
	if nodes != uint64(len(fleet)) || off != 5 || blips != 0 {
		t.Errorf("nodes %d, off region %d, blips recorded %d; want %d, 5, 0", nodes, off, blips, len(fleet))
	}

	dashboard(ctx, t, st, db)
}

// dashboard runs every panel and variable query; all must parse and, except
// for the list of failed checks, return rows.
func dashboard(ctx context.Context, t *testing.T, st *store.Store, db string) {
	raw, err := os.ReadFile("../../dashboards/geocheck.json")
	if err != nil {
		t.Fatal(err)
	}
	type query struct {
		SQL string `json:"rawSql"`
	}
	type panel struct {
		Title   string  `json:"title"`
		Targets []query `json:"targets"`
		Panels  []panel `json:"panels"`
	}
	var d struct {
		Panels     []panel `json:"panels"`
		Templating struct {
			List []struct {
				Name  string          `json:"name"`
				Type  string          `json:"type"`
				Query json.RawMessage `json:"query"`
			} `json:"list"`
		} `json:"templating"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	run := func(title, sql string) {
		t.Helper()
		sql = strings.NewReplacer(
			"$__timeFilter(ts)", "ts >= now() - INTERVAL 8 DAY",
			"$__timeFilter(c.ts)", "c.ts >= now() - INTERVAL 8 DAY",
			"has([${node:sqlstring}], node)", "has([node], node)",
			"has([${node:sqlstring}], c.node)", "has(['fi-hel-1'], c.node)",
			"has([${node:sqlstring}], s.node)", "has(['fi-hel-1', 'de-fra-1'], s.node)",
			"${category:sqlstring}", "'services', 'access'",
			"${service:sqlstring}", "'Google'",
			"remnawave.", db+".").Replace(sql)
		if strings.Contains(sql, "$") {
			t.Errorf("%s: unknown macro in\n%s", title, sql)
			return
		}
		rows, err := st.Conn().Query(ctx, sql)
		if err != nil {
			t.Errorf("%s: %v\n%s", title, err, sql)
			return
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil {
			t.Errorf("%s: %v", title, err)
		}
		if n == 0 && title != "Checks without an answer" {
			t.Errorf("%s: no rows", title)
		}
	}
	var walk func([]panel)
	walk = func(panels []panel) {
		for _, p := range panels {
			for _, q := range p.Targets {
				run(p.Title, q.SQL)
			}
			walk(p.Panels)
		}
	}
	walk(d.Panels)
	for _, v := range d.Templating.List {
		if v.Type == "query" {
			var q query
			if err := json.Unmarshal(v.Query, &q); err != nil {
				t.Fatal(err)
			}
			run("variable "+v.Name, q.SQL)
		}
	}
}
