package gh

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestDailyGatewayTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &GitHub{}
		send := func(caller, path, outcome string) {
			g.countRequest(WithCaller(t.Context(), caller), "POST", "https://api.github.com"+path, outcome)
		}
		quota := func(resource, remaining string) {
			h := http.Header{}
			h.Set("X-RateLimit-Resource", resource)
			h.Set("X-RateLimit-Remaining", remaining)
			g.noteQuota(h)
		}
		time.Sleep(15 * time.Second)
		g.EnableRequestLog("serve")
		const shadow = "crq-v3-shadow@host"
		const live = "crq-v3@host"
		const repo = "/repos/example/app"
		// Omit startup's partial minute, including its quota sample.
		send(shadow, repo, "200")
		quota("core", "1")
		time.Sleep(45 * time.Second)
		start := time.Now()
		send(shadow, repo, "200")
		send(shadow, repo, "304")
		send(live, repo, outcomeCached)
		send(live, repo, outcomeThrottled)
		quota("core", "32")
		quota("core", "40")
		quota("core", "missing")
		time.Sleep(59 * time.Minute)
		send(live, repo, "422")
		send(shadow, "/graphql", "200")
		quota("graphql", "0")
		short := g.Requests(time.Hour).Day
		if short == nil || short.Minutes != 59 || short.All.PeakHour != nil || short.All.Total != (TrafficCounts{REST: 1}) ||
			short.LowestCore == nil || *short.LowestCore != 32 || short.LowestGraphQL != nil {
			t.Fatalf("partial report = %+v", short)
		}
		// The peak straddles a clock-hour boundary. Minute zero is out
		// of that window and must not be counted in it.
		time.Sleep(time.Minute)
		send("v3-poll", repo, "201") // a writer in the gateway's own process
		send("crq-v3-shadow-extra@host", repo, "200")
		send(shadow, "/graphql", outcomeLimited)
		send(live, "/graphql", "503")
		send("serve", repo, outcomeError)
		quota("graphql", "60")
		time.Sleep(time.Minute)
		d := g.Requests(30 * time.Second).Day
		if d.Complete || d.Minutes != 61 || !d.Start.Equal(start) || !d.End.Equal(time.Now()) ||
			d.LowestGraphQL == nil || *d.LowestGraphQL != 0 || d.LowestCore == nil || *d.LowestCore != 32 {
			t.Fatalf("coverage = %+v", d)
		}
		if d.All.Total != (TrafficCounts{REST: 4, GraphQL: 1, Refused: 1, Failed: 2}) ||
			d.All.PeakHour == nil || *d.All.PeakHour != (TrafficCounts{REST: 3, GraphQL: 1, Refused: 1, Failed: 2}) ||
			d.Active.Total != (TrafficCounts{REST: 2, Failed: 1}) ||
			d.Shadow.Total != (TrafficCounts{REST: 1, GraphQL: 1, Refused: 1}) {
			t.Fatalf("daily traffic = %+v, peaks %+v", d, d.All.PeakHour)
		}
		// A current-minute update must not evict the first minute of a full day.
		time.Sleep(24*time.Hour - 61*time.Minute)
		send(live, repo, "201")
		full := g.Requests(time.Hour).Day
		if !full.Complete || full.Minutes != 1440 || full.All.Total != d.All.Total || *full.Shadow.PeakHour != (TrafficCounts{REST: 1, GraphQL: 1, Refused: 1}) {
			t.Fatalf("full day = %+v", full)
		}
		time.Sleep(time.Minute)
		next := g.Requests(time.Hour).Day
		if !next.Complete || next.LowestCore != nil || next.Shadow.Total.REST != 0 || next.Active.Total.REST != 3 || next.Active.PeakHour.REST != 2 {
			t.Fatalf("next day = %+v", next)
		}
		time.Sleep(24 * time.Hour)
		idle := g.Requests(time.Hour).Day
		if !idle.Complete || idle.All.Total != (TrafficCounts{}) || idle.LowestGraphQL != nil || *idle.Active.PeakHour != (TrafficCounts{}) {
			t.Fatalf("idle day = %+v", idle)
		}
		g.EnableRequestLog("serve")
		if restarted := g.Requests(time.Hour).Day; restarted.Complete || restarted.Minutes != 0 || restarted.All.PeakHour != nil {
			t.Fatalf("restarted gateway = %+v", restarted)
		}
	})
}
