package gh

import (
	"strings"
	"time"
)

// RequestDay covers complete minutes since this gateway started, up to a day.
// All includes the two v3 groups. Caller names are self-reported.
type RequestDay struct {
	Start         time.Time  `json:"start"`
	End           time.Time  `json:"end"`
	Minutes       int        `json:"minutes"`
	Complete      bool       `json:"complete"`
	All           DayTraffic `json:"all"`
	Shadow        DayTraffic `json:"v3_shadow"`
	Active        DayTraffic `json:"v3_active"`
	LowestCore    *int       `json:"lowest_core_remaining,omitempty"`
	LowestGraphQL *int       `json:"lowest_graphql_remaining,omitempty"`
}

type DayTraffic struct {
	Total TrafficCounts `json:"total"`
	// Each counter peaks independently over consecutive 60-minute windows.
	PeakHour *TrafficCounts `json:"peak_hour,omitempty"`
}

// REST and GraphQL count requests, not GraphQL points. Refusals and
// transport or server failures are separate from these counted requests.
type TrafficCounts struct {
	REST    int `json:"rest"`
	GraphQL int `json:"graphql"`
	Refused int `json:"refused"`
	Failed  int `json:"failed"`
}

const dayMinutes = 24 * 60

const (
	allTraffic = iota
	shadowTraffic
	activeTraffic
	trafficGroups
)

// One slot for the current minute in addition to the completed minutes.
// The longer log retains neither caller identities nor endpoints.
type requestDayLog [dayMinutes + 1]trafficMinute

type trafficMinute struct {
	at            int64
	counts        [trafficGroups]TrafficCounts
	core, graphql int
}

func (d *requestDayLog) bucket(minute int64) *trafficMinute {
	b := &d[minute%int64(len(d))]
	if b.at != minute {
		*b = trafficMinute{at: minute, core: -1, graphql: -1}
	}
	return b
}

func (m *trafficMinute) record(k requestKey) {
	var row RequestRow
	row.add(k.outcome, 1)
	add := func(c *TrafficCounts) {
		if k.route == "/graphql" {
			c.GraphQL += row.Counted
		} else {
			c.REST += row.Counted
		}
		c.Refused += row.Refused
		c.Failed += row.Failed
	}
	add(&m.counts[allTraffic])
	caller, _, _ := strings.Cut(k.caller, "@")
	switch caller {
	case "crq-v3-shadow":
		add(&m.counts[shadowTraffic])
	case "crq-v3", "crq", "v3-discovery", "v3-poll", "v3-webhook":
		// A separate writer sends every request under its own name. One in
		// this process says what each of them is for.
		add(&m.counts[activeTraffic])
	}
}

func (m *trafficMinute) note(resource string, n int) {
	switch resource {
	case "core":
		if m.core < 0 || n < m.core {
			m.core = n
		}
	case "graphql":
		if m.graphql < 0 || n < m.graphql {
			m.graphql = n
		}
	}
}

func (c *TrafficCounts) add(n TrafficCounts, sign int) {
	c.REST += sign * n.REST
	c.GraphQL += sign * n.GraphQL
	c.Refused += sign * n.Refused
	c.Failed += sign * n.Failed
}

func (d *requestDayLog) summary(since, now time.Time) *RequestDay {
	end := now.UTC().Truncate(time.Minute)
	minutes := max(0, min(dayMinutes, int(end.Sub(since)/time.Minute)))
	start := end.Add(-time.Duration(minutes) * time.Minute)
	r := &RequestDay{Start: start, End: end, Minutes: minutes, Complete: minutes == dayMinutes}
	low := func(previous *int, n int) *int {
		if n >= 0 {
			if previous == nil {
				return new(n)
			}
			*previous = min(*previous, n)
		}
		return previous
	}
	var hour [trafficGroups]TrafficCounts
	groups := [trafficGroups]*DayTraffic{allTraffic: &r.All, shadowTraffic: &r.Shadow, activeTraffic: &r.Active}
	for i := range minutes {
		at := start.Unix()/60 + int64(i)
		b := &d[at%int64(len(d))]
		if b.at == at {
			r.LowestCore = low(r.LowestCore, b.core)
			r.LowestGraphQL = low(r.LowestGraphQL, b.graphql)
			for group := range groups {
				groups[group].Total.add(b.counts[group], 1)
				hour[group].add(b.counts[group], 1)
			}
		}
		if i >= 60 {
			prev := &d[(at-60)%int64(len(d))]
			if prev.at == at-60 {
				for group := range groups {
					hour[group].add(prev.counts[group], -1)
				}
			}
		}
		if i >= 59 {
			for group, t := range groups {
				if t.PeakHour == nil {
					t.PeakHour = new(TrafficCounts)
				}
				p, h := t.PeakHour, hour[group]
				p.REST = max(p.REST, h.REST)
				p.GraphQL = max(p.GraphQL, h.GraphQL)
				p.Failed = max(p.Failed, h.Failed)
				p.Refused = max(p.Refused, h.Refused)
			}
		}
	}
	return r
}
