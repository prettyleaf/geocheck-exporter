// Package track decides which observations are real changes.
//
// Services flap: a probe times out, a CDN answers from a neighbouring region
// once. A missing answer is therefore never a change, and a new value only
// counts once it has been seen in several consecutive reports.
package track

import (
	"time"

	"geocheck-exporter/internal/report"
)

// Key identifies one check on one node across reports.
type Key struct {
	Category, ID, Kind, Family string
}

// KeyOf returns the identity of an observation.
func KeyOf(o report.Observation) Key {
	return Key{Category: o.Category, ID: o.ID, Kind: o.Kind, Family: o.Family}
}

// State is the confirmed value of one check and the candidate replacing it.
type State struct {
	Name     string
	Value    string // confirmed; empty until the check first answers
	Detail   string
	Error    string // why the latest report has no value
	Since    time.Time
	LastSeen time.Time
	// Mismatch marks a service that places the node outside its expected country.
	Mismatch     bool
	Pending      string
	PendingCount uint8
}

// Change is a confirmed transition.
type Change struct {
	Key
	Name     string
	Old, New string
	Detail   string
	// OldMismatch and Mismatch tell moving away from the expected country
	// apart from coming back to it.
	OldMismatch, Mismatch bool
}

// Apply folds a report into the node's state. prev is left untouched, so a
// failed write can simply be retried.
func Apply(prev map[Key]State, obs []report.Observation, expected string, now time.Time, confirmations int) (next map[Key]State, changes []Change) {
	next = make(map[Key]State, len(prev)+len(obs))
	for k, s := range prev {
		next[k] = s
	}
	for _, o := range obs {
		key := KeyOf(o)
		s := next[key]
		s.Name, s.LastSeen, s.Error = o.Name, now, o.Error

		switch {
		case o.Value == "":
			// No answer: keep what is known, including a pending candidate.
		case s.Value == "":
			// First answer ever is the baseline, not a change.
			s.Value, s.Detail, s.Since = o.Value, o.Detail, now
			s.Pending, s.PendingCount = "", 0
		case o.Value == s.Value:
			s.Detail = o.Detail
			s.Pending, s.PendingCount = "", 0
		default:
			if s.Pending != o.Value {
				s.Pending, s.PendingCount = o.Value, 0
			}
			s.PendingCount++
			if int(s.PendingCount) >= confirmations {
				changes = append(changes, Change{
					Key: key, Name: o.Name, Old: s.Value, New: o.Value, Detail: o.Detail,
					OldMismatch: s.Mismatch, Mismatch: mismatch(key, o.Value, expected),
				})
				s.Value, s.Detail, s.Since = o.Value, o.Detail, now
				s.Pending, s.PendingCount = "", 0
			}
		}
		s.Mismatch = mismatch(key, s.Value, expected)
		next[key] = s
	}
	return next, changes
}

func mismatch(k Key, value, expected string) bool {
	return k.Kind == report.KindCountry && k.Category == report.Services &&
		value != "" && expected != "" && value != expected
}
