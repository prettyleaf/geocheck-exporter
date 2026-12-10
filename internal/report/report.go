// Package report reads the JSON document geocheck prints and flattens it into
// uniform observations the hub can store and compare.
package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/text/language"
)

// Schema is the geocheck JSON schema version this package understands.
const Schema = 1

// Categories group observations; they are also what NOTIFY_CATEGORIES lists.
const (
	Services   = "services"   // region and availability at consumer services
	Access     = "access"     // whether a service will actually serve the address
	Identity   = "identity"   // public address and autonomous system
	Consensus  = "consensus"  // the country most sources agree on
	GeoIP      = "geoip"      // GeoIP databases
	CDN        = "cdn"        // which CDN edge answers
	AI         = "ai"         // AI API endpoints
	Reputation = "reputation" // datacenter / VPN / proxy classification
	Portal     = "portal"     // operating-system connectivity checks
	Path       = "path"       // how directly major networks are reached
)

// Categories lists every category in display order.
var Categories = []string{Services, Access, Identity, Consensus, GeoIP, CDN, AI, Reputation, Portal, Path}

// Kinds say how to read an observation's value.
const (
	KindCountry      = "country"      // ISO 3166-1 alpha-2
	KindAvailability = "availability" // yes / no, no is bad
	KindBlocked      = "blocked"      // yes / no, yes is bad
	KindState        = "state"        // available / restricted / blocked, ...
	KindText         = "text"
)

// Observation is one measured fact. An empty Value means the check gave no
// answer this time, which is never treated as a change.
type Observation struct {
	Category string
	ID       string
	Name     string
	Kind     string
	Family   string // ipv4, ipv6, or empty when the check is not per family
	Value    string
	Detail   string
	Error    string
	RTT      float64
}

// Report is the subset of the geocheck document that is used here.
type Report struct {
	Schema     int    `json:"schema"`
	Tool       string `json:"tool"`
	DurationMS int64  `json:"duration_ms"`
	Identity   struct {
		IPv4    string `json:"ipv4"`
		IPv6    string `json:"ipv6"`
		ASN     uint32 `json:"asn"`
		ASName  string `json:"as_name"`
		Org     string `json:"org"`
		Country string `json:"as_country"`
	} `json:"identity"`
	Findings []struct {
		Title    string `json:"title"`
		Severity string `json:"severity"`
	} `json:"findings"`
	Reputation *struct {
		Type  string   `json:"type"`
		Risk  int      `json:"risk"`
		Flags []string `json:"flags"`
		Error string   `json:"error"`
	} `json:"reputation"`
	Consensus map[string][]struct {
		Code    string  `json:"code"`
		Percent float64 `json:"percent"`
	} `json:"consensus"`
	Geo    map[string][]geoCheck `json:"geo"`
	Portal *struct {
		Endpoints []struct {
			ID      string  `json:"id"`
			Name    string  `json:"name"`
			Verdict string  `json:"verdict"`
			Detail  string  `json:"detail"`
			Error   string  `json:"error"`
			RTT     float64 `json:"rtt_ms"`
		} `json:"endpoints"`
	} `json:"connectivity_checks"`
	Access []stateCheck `json:"stash_checks"`
	AI     []stateCheck `json:"ai_endpoints"`
	Path   *struct {
		Score   int     `json:"score"`
		FloorMS float64 `json:"latency_floor_ms"`
		Targets []struct {
			ID      string  `json:"id"`
			Name    string  `json:"name"`
			Verdict string  `json:"verdict"`
			Error   string  `json:"error"`
			RTT     float64 `json:"rtt_ms"`
		} `json:"targets"`
	} `json:"connectivity"`
}

type geoCheck struct {
	ID   string    `json:"id"`
	Name string    `json:"name"`
	Kind string    `json:"kind"`
	IPv4 *geoValue `json:"ipv4"`
	IPv6 *geoValue `json:"ipv6"`
}

type geoValue struct {
	Value string `json:"value"`
	Error string `json:"error"`
}

type stateCheck struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	State  string  `json:"state"`
	Region string  `json:"region"`
	Detail string  `json:"detail"`
	Error  string  `json:"error"`
	RTT    float64 `json:"rtt_ms"`
}

// Parse decodes a geocheck JSON document.
func Parse(raw []byte) (*Report, error) {
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decode geocheck report: %w", err)
	}
	if r.Schema != Schema {
		return nil, fmt.Errorf("unsupported geocheck schema %d, want %d", r.Schema, Schema)
	}
	if r.Identity.IPv4 == "" && r.Identity.IPv6 == "" {
		return nil, errors.New("geocheck report has no public address")
	}
	return &r, nil
}

// Country is the country most sources agree on and the share that does,
// IPv4 first.
func (r *Report) Country() (code string, percent float64) {
	for _, family := range []string{"ipv4", "ipv6"} {
		if rows := r.Consensus[family]; len(rows) > 0 {
			return rows[0].Code, rows[0].Percent
		}
	}
	return "", 0
}

// Alerts returns the titles of the alert-level findings: a tunnel carrying the
// default route, intercepted DNS.
func (r *Report) Alerts() []string {
	out := []string{}
	for _, f := range r.Findings {
		if f.Severity == "alert" {
			out = append(out, f.Title)
		}
	}
	return out
}

// Observations flattens the report.
func (r *Report) Observations() []Observation {
	var out []Observation
	add := func(o Observation) { out = append(out, o) }

	if r.Identity.IPv4 != "" {
		add(Observation{Category: Identity, ID: "address", Name: "IP", Kind: KindText, Family: "ipv4", Value: r.Identity.IPv4})
	}
	if r.Identity.IPv6 != "" {
		add(Observation{Category: Identity, ID: "address", Name: "IP", Kind: KindText, Family: "ipv6", Value: r.Identity.IPv6})
	}
	if r.Identity.ASN != 0 {
		add(Observation{Category: Identity, ID: "asn", Name: "ASN", Kind: KindText,
			Value: "AS" + strconv.FormatUint(uint64(r.Identity.ASN), 10), Detail: r.Identity.ASName})
	}
	for _, family := range []string{"ipv4", "ipv6"} {
		if rows := r.Consensus[family]; len(rows) > 0 {
			add(Observation{Category: Consensus, ID: "country", Name: "Consensus", Kind: KindCountry, Family: family,
				Value: rows[0].Code, Detail: strconv.FormatFloat(rows[0].Percent, 'f', 0, 64) + "%"})
		}
	}

	// Services that already have a region check of their own. The access checks
	// repeat some of them, and one row per service is enough.
	regional := map[string]bool{}
	for _, group := range []string{Services, GeoIP, CDN} {
		for _, c := range r.Geo[group] {
			if group == Services && c.Kind == KindCountry {
				regional[baseName(c.Name)] = true
			}
			for _, v := range []struct {
				family string
				value  *geoValue
			}{{"ipv4", c.IPv4}, {"ipv6", c.IPv6}} {
				if v.value == nil {
					continue
				}
				add(Observation{Category: group, ID: c.ID, Name: c.Name, Kind: c.Kind, Family: v.family,
					Value: v.value.Value, Error: v.value.Error})
			}
		}
	}

	for _, c := range r.Access {
		add(c.observation(Access))
		// Claude, Gemini and NotebookLM name their region only here.
		if region := alpha2(c.Region); region != "" && !regional[baseName(c.Name)] {
			add(Observation{Category: Services, ID: c.ID, Name: c.Name, Kind: KindCountry, Value: region})
		}
	}
	for _, c := range r.AI {
		add(c.observation(AI))
	}

	if rep := r.Reputation; rep != nil {
		flags := strings.Join(rep.Flags, ", ")
		if flags == "" && rep.Error == "" {
			flags = "none"
		}
		add(Observation{Category: Reputation, ID: "type", Name: "Address type", Kind: KindText, Value: rep.Type, Error: rep.Error})
		add(Observation{Category: Reputation, ID: "flags", Name: "Reputation flags", Kind: KindText, Value: flags, Error: rep.Error})
	}
	if r.Portal != nil {
		for _, e := range r.Portal.Endpoints {
			add(Observation{Category: Portal, ID: e.ID, Name: e.Name, Kind: KindState, Value: e.Verdict,
				Detail: e.Detail, Error: e.Error, RTT: e.RTT})
		}
	}
	if r.Path != nil {
		for _, t := range r.Path.Targets {
			o := Observation{Category: Path, ID: t.ID, Name: t.Name, Kind: KindState, Value: t.Verdict, Error: t.Error, RTT: t.RTT}
			if o.Value == "unknown" {
				o.Value = ""
			}
			add(o)
		}
	}
	return out
}

func (c stateCheck) observation(category string) Observation {
	o := Observation{Category: category, ID: c.ID, Name: c.Name, Kind: KindState,
		Value: c.State, Detail: c.Detail, Error: c.Error, RTT: c.RTT}
	// "error" means the check reached no conclusion, not that anything changed.
	if o.Value == "error" {
		o.Value = ""
		if o.Error == "" {
			o.Error = o.Detail
		}
		o.Detail = ""
	}
	return o
}

// baseName drops a qualifier: "ChatGPT (web)" -> "chatgpt".
func baseName(name string) string {
	if i := strings.Index(name, " ("); i > 0 {
		name = name[:i]
	}
	return strings.ToLower(name)
}

// alpha2 normalises a country code; Gemini reports ISO 3166-1 alpha-3.
func alpha2(code string) string {
	if len(code) != 2 && len(code) != 3 {
		return ""
	}
	region, err := language.ParseRegion(code)
	if err != nil || !region.IsCountry() {
		return ""
	}
	return region.String()
}
