package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"geocheck-exporter/internal/notify"
	"geocheck-exporter/internal/report"
	"geocheck-exporter/internal/store"
	"geocheck-exporter/internal/track"
)

const token = "0123456789abcdef"

type fakeStore struct {
	fail    error
	saved   int
	changes []track.Change
}

func (f *fakeStore) Load(context.Context) (map[string]*store.NodeState, error) {
	return map[string]*store.NodeState{}, nil
}
func (f *fakeStore) Ping(context.Context) error { return nil }
func (f *fakeStore) Save(_ context.Context, _ store.Meta, _ *report.Report, _ []report.Observation, _ map[track.Key]track.State, c []track.Change) error {
	if f.fail != nil {
		return f.fail
	}
	f.saved++
	f.changes = append(f.changes, c...)
	return nil
}

type fakeNotifier struct{ events []notify.Event }

func (f *fakeNotifier) Notify(e notify.Event) { f.events = append(f.events, e) }

type bench struct {
	*testing.T
	hub    http.Handler
	store  *fakeStore
	notify *fakeNotifier
}

func newBench(t *testing.T) *bench {
	b := &bench{T: t, store: &fakeStore{}, notify: &fakeNotifier{}}
	h, err := New(context.Background(), Options{Token: token, Confirmations: 2, Recheck: 10 * time.Minute,
		Categories: map[string]bool{report.Services: true}}, b.store, b.notify, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	b.hub = h.Handler()
	return b
}

func (b *bench) post(auth, body string) (int, Reply) {
	b.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/reports", strings.NewReader(body))
	r.Header.Set("Authorization", auth)
	w := httptest.NewRecorder()
	b.hub.ServeHTTP(w, r)
	var reply Reply
	_ = json.Unmarshal(w.Body.Bytes(), &reply)
	return w.Code, reply
}

// send posts a report in which Google sees region and one GeoIP database geoip.
func (b *bench) send(id, google, geoip string) (int, Reply) {
	b.Helper()
	return b.post("Bearer "+token, fmt.Sprintf(`{"id":%q,"node":"nl-1","expected_region":"nl","report":{"schema":1,"identity":{"ipv4":"192.0.2.1"},
		"geo":{"services":[{"id":"google","name":"Google","kind":"country","ipv4":{"value":%q}}],
		"geoip":[{"id":"maxmind","name":"maxmind.com","kind":"country","ipv4":{"value":%q}}]}}}`, id, google, geoip))
}

func TestChangeIsConfirmedThenAnnounced(t *testing.T) {
	b := newBench(t)
	if code, reply := b.send("1", "NL", "NL"); code != 200 || reply.RecheckSeconds != 0 {
		t.Fatalf("baseline: %d %+v", code, reply)
	}
	if _, reply := b.send("2", "RU", "NL"); reply.RecheckSeconds != 600 {
		t.Errorf("a pending change should ask for an early recheck, got %+v", reply)
	}
	if len(b.notify.events) != 0 {
		t.Fatal("announced before it was confirmed")
	}
	if _, reply := b.send("3", "RU", "NL"); reply.RecheckSeconds != 0 {
		t.Errorf("nothing is pending any more, got %+v", reply)
	}
	if len(b.notify.events) != 1 {
		t.Fatalf("events = %+v, want one", b.notify.events)
	}
	if c := b.notify.events[0].Changes[0]; c.Old != "NL" || c.New != "RU" || !c.Mismatch {
		t.Errorf("change = %+v", c)
	}
}

func TestMutedCategoryIsStoredOnly(t *testing.T) {
	b := newBench(t)
	b.send("1", "NL", "NL")
	if _, reply := b.send("2", "NL", "DE"); reply.RecheckSeconds != 0 {
		t.Errorf("a muted category should not cause rechecks, got %+v", reply)
	}
	b.send("3", "NL", "DE")
	if len(b.store.changes) != 1 || len(b.notify.events) != 0 {
		t.Errorf("stored %d changes and announced %d, want 1 and 0", len(b.store.changes), len(b.notify.events))
	}
}

func TestRetriedDeliveryCountsOnce(t *testing.T) {
	b := newBench(t)
	b.send("1", "NL", "NL")
	b.send("2", "RU", "NL")
	b.send("2", "RU", "NL") // the agent never saw the first answer
	if b.store.saved != 2 || len(b.notify.events) != 0 {
		t.Errorf("saved %d, announced %d, want 2 and 0", b.store.saved, len(b.notify.events))
	}
}

func TestStorageFailureLosesNothing(t *testing.T) {
	b := newBench(t)
	b.send("1", "NL", "NL")
	b.send("2", "RU", "NL")
	b.store.fail = errors.New("down")
	if code, _ := b.send("3", "RU", "NL"); code != http.StatusServiceUnavailable || len(b.notify.events) != 0 {
		t.Fatalf("code %d, events %d", code, len(b.notify.events))
	}
	b.store.fail = nil
	b.send("3", "RU", "NL")
	if len(b.notify.events) != 1 {
		t.Errorf("the change was lost: %+v", b.notify.events)
	}
}

func TestRejects(t *testing.T) {
	b := newBench(t)
	ok := `{"id":"1","node":"n","report":{"schema":1,"identity":{"ipv4":"192.0.2.1"}}}`
	for name, tc := range map[string]struct {
		auth, body string
		want       int
	}{
		"no token":    {"", ok, 401},
		"wrong token": {"Bearer nope", ok, 401},
		"bad json":    {"Bearer " + token, `{`, 400},
		"no node":     {"Bearer " + token, strings.Replace(ok, `"n"`, `" "`, 1), 400},
		"no report":   {"Bearer " + token, `{"id":"1","node":"n"}`, 400},
		"bad region":  {"Bearer " + token, strings.Replace(ok, `"node"`, `"expected_region":"NLD","node"`, 1), 400},
		"accepted":    {"Bearer " + token, ok, 200},
	} {
		if code, _ := b.post(tc.auth, tc.body); code != tc.want {
			t.Errorf("%s: %d, want %d", name, code, tc.want)
		}
	}
}
