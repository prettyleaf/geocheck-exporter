package report

import (
	"os"
	"testing"
)

func demo(t *testing.T) *Report {
	t.Helper()
	raw, err := os.ReadFile("testdata/demo.json") // geocheck --demo --json
	if err != nil {
		t.Fatal(err)
	}
	r, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func find(obs []Observation, category, id, kind, family string) *Observation {
	for i, o := range obs {
		if o.Category == category && o.ID == id && o.Kind == kind && o.Family == family {
			return &obs[i]
		}
	}
	return nil
}

func TestObservationsOfDemoReport(t *testing.T) {
	r := demo(t)
	if code, pct := r.Country(); code != "NL" || pct != 87.5 {
		t.Errorf("Country() = %s %v, want NL 87.5", code, pct)
	}
	obs := r.Observations()
	for _, want := range []Observation{
		{Category: Services, ID: "google", Kind: KindCountry, Family: "ipv6", Value: "NL"},
		{Category: Services, ID: "google_captcha", Kind: KindBlocked, Family: "ipv4", Value: "no"},
		{Category: Access, ID: "claude_access", Kind: KindState, Value: "blocked"},
		{Category: Services, ID: "gemini_access", Kind: KindCountry, Value: "NL"},
		{Category: Identity, ID: "asn", Kind: KindText, Value: "AS64496"},
		{Category: Consensus, ID: "country", Kind: KindCountry, Family: "ipv4", Value: "NL"},
		{Category: AI, ID: "deepseek", Kind: KindState, Value: "blocked"},
		{Category: Path, ID: "google", Kind: KindState, Value: "direct"},
	} {
		got := find(obs, want.Category, want.ID, want.Kind, want.Family)
		if got == nil || got.Value != want.Value {
			t.Errorf("%s/%s %s = %+v, want value %q", want.Category, want.ID, want.Family, got, want.Value)
		}
	}
	// Netflix has a region check of its own, so the access check must not add
	// a second Netflix row.
	if o := find(obs, Services, "netflix_access", KindCountry, ""); o != nil {
		t.Errorf("duplicate region row: %+v", o)
	}

	seen := map[Observation]bool{}
	for _, o := range obs {
		k := Observation{Category: o.Category, ID: o.ID, Kind: o.Kind, Family: o.Family}
		if seen[k] {
			t.Errorf("two observations share the key %+v", k)
		}
		seen[k] = true
	}
}

func TestAccessErrorIsNoAnswerButKeepsRegion(t *testing.T) {
	r, err := Parse([]byte(`{"schema":1,"identity":{"ipv4":"192.0.2.1"},"stash_checks":[
		{"id":"claude_access","name":"Claude","state":"error","region":"NL","detail":"challenged"},
		{"id":"gemini_access","name":"Gemini","state":"blocked","region":"RUS"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	obs := r.Observations()
	if o := find(obs, Access, "claude_access", KindState, ""); o == nil || o.Value != "" || o.Error != "challenged" {
		t.Errorf("claude state = %+v, want no value and the reason as error", o)
	}
	if o := find(obs, Services, "claude_access", KindCountry, ""); o == nil || o.Value != "NL" {
		t.Errorf("claude region = %+v, want NL", o)
	}
	if o := find(obs, Services, "gemini_access", KindCountry, ""); o == nil || o.Value != "RU" {
		t.Errorf("gemini region = %+v, want RUS normalised to RU", o)
	}
}

func TestParseRejects(t *testing.T) {
	for name, raw := range map[string]string{
		"not json":   `nope`,
		"new schema": `{"schema":2,"identity":{"ipv4":"192.0.2.1"}}`,
		"no address": `{"schema":1}`,
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
