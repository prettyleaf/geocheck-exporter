package track

import (
	"testing"
	"time"

	"geocheck-exporter/internal/report"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func google(value string) []report.Observation {
	return []report.Observation{{Category: report.Services, ID: "google", Name: "Google", Kind: report.KindCountry, Family: "ipv4", Value: value}}
}

// feed applies values hour by hour and returns the changes as "old>new".
func feed(t *testing.T, confirmations int, values ...string) (map[Key]State, []string) {
	t.Helper()
	var state map[Key]State
	var out []string
	for i, v := range values {
		var changes []Change
		state, changes = Apply(state, google(v), "NL", t0.Add(time.Duration(i)*time.Hour), confirmations)
		for _, c := range changes {
			out = append(out, c.Old+">"+c.New)
		}
	}
	return state, out
}

func TestApply(t *testing.T) {
	for _, tc := range []struct {
		name          string
		confirmations int
		values        []string
		want          []string
	}{
		{"baseline is silent", 2, []string{"NL", "NL"}, nil},
		{"first answer after errors is silent", 1, []string{"", "", "RU"}, nil},
		{"single blip", 2, []string{"NL", "RU", "NL", "RU", "NL"}, nil},
		{"confirmed", 2, []string{"NL", "RU", "RU", "RU"}, []string{"NL>RU"}},
		{"no answer is not a change", 1, []string{"NL", "", "NL"}, nil},
		{"no answer does not reset a candidate", 2, []string{"NL", "RU", "", "RU"}, []string{"NL>RU"}},
		{"candidates do not add up", 2, []string{"NL", "RU", "DE", "RU"}, nil},
		{"there and back", 2, []string{"NL", "RU", "RU", "NL", "NL"}, []string{"NL>RU", "RU>NL"}},
		{"immediate", 1, []string{"NL", "RU"}, []string{"NL>RU"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := feed(t, tc.confirmations, tc.values...)
			if len(got) != len(tc.want) {
				t.Fatalf("changes = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("changes = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestApplyLeavesPreviousStateAlone(t *testing.T) {
	prev, _ := feed(t, 2, "NL", "RU")
	for range 2 { // a retry after a failed write must give the same answer
		_, changes := Apply(prev, google("RU"), "NL", t0, 2)
		if len(changes) != 1 || !changes[0].Mismatch || changes[0].OldMismatch {
			t.Fatalf("changes = %+v", changes)
		}
	}
}
