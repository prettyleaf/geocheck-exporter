package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"geocheck-exporter/internal/hub"
)

func newAgent(t *testing.T, url, script string) *Agent {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "geocheck")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	a := New(Options{HubURL: url, Token: "secret", Node: "nl-1", Binary: bin, Args: []string{"-4"}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.backoff = time.Millisecond
	return a
}

const goodReport = `[ "$*" = "--json --quiet -4" ] || exit 9
echo '{"schema":1,"identity":{"ipv4":"192.0.2.1"}}'`

func TestOnceRetriesWithTheSameID(t *testing.T) {
	var ids []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s hub.Submission
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil || s.Node != "nl-1" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("submission = %+v, %v", s, err)
		}
		if ids = append(ids, s.ID); len(ids) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"recheck_seconds":600}`))
	}))
	defer srv.Close()
	reply, err := newAgent(t, srv.URL, goodReport).Once(context.Background())
	if err != nil || reply.RecheckSeconds != 600 {
		t.Fatalf("reply = %+v, %v", reply, err)
	}
	if len(ids) != 3 || ids[0] != ids[2] || ids[0] == "" {
		t.Errorf("ids = %v, want the same one three times", ids)
	}
}

func TestOnceGivesUpOnRejection(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, "invalid token", http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := newAgent(t, srv.URL, goodReport).Once(context.Background())
	if err == nil || !strings.Contains(err.Error(), "invalid token") || calls != 1 {
		t.Errorf("err = %v after %d calls", err, calls)
	}
}

func TestOnceReportsGeocheckFailure(t *testing.T) {
	_, err := newAgent(t, "http://127.0.0.1:1", `echo "no working connectivity" >&2; exit 1`).Once(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no working connectivity") {
		t.Errorf("err = %v", err)
	}
}
