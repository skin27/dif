package gateway

import "testing"

const basicCounts = `"exchangesTotal":5,"exchangesCompleted":3,"exchangesFailed":2,"exchangesPending":1,` +
	`"transactionsTotal":5,"transactionsCompleted":3,"transactionsFailed":2,"transactionsPending":1`

func TestFlowStatsBasic(t *testing.T) {
	s := FlowStats{Flow: NewStatsFlow("orders", Counts{Completed: 3, Failed: 2, Pending: 1})}
	if got, want := marshal(t, s), `{"flow":{"id":"orders",`+basicCounts+`}}`; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestFlowStatsFull(t *testing.T) {
	f := NewStatsFlow("orders", Counts{Completed: 3, Failed: 2, Pending: 1})
	f.StatsDetails = &StatsDetails{Status: StatusStarted, Timeout: 3000, Uptime: "1m2s", UptimeMillis: 62000,
		LastFailed: 1700000000123, LastCompleted: 1700000000456, MeanProcessingTime: 4, MaxProcessingTime: 9, LastProcessingTime: 2}
	want := `{"flow":{"id":"orders",` + basicCounts + `,"status":"started","timeout":3000,"uptime":"1m2s","uptimeMillis":62000,` +
		`"lastFailed":1700000000123,"lastCompleted":1700000000456,"meanProcessingTime":4,"maxProcessingTime":9,"lastProcessingTime":2}}`
	if got := marshal(t, FlowStats{Flow: f}); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestFlowStatsFullWithMetadata(t *testing.T) {
	f := NewStatsFlow("orders", Counts{})
	f.StatsDetails = &StatsDetails{Status: StatusStopped, Timeout: 3000, Uptime: "0"}
	f.StatsMetadata = &StatsMetadata{Name: "Orders", Version: "3", Tenant: "acme"}
	zero := `"exchangesTotal":0,"exchangesCompleted":0,"exchangesFailed":0,"exchangesPending":0,` +
		`"transactionsTotal":0,"transactionsCompleted":0,"transactionsFailed":0,"transactionsPending":0`
	want := `{"flow":{"id":"orders",` + zero + `,"status":"stopped","timeout":3000,"uptime":"0","uptimeMillis":0,` +
		`"lastFailed":0,"lastCompleted":0,"meanProcessingTime":0,"maxProcessingTime":0,"lastProcessingTime":0,` +
		`"name":"Orders","tenant":"acme","version":"3"}}`
	if got := marshal(t, FlowStats{Flow: f}); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	// Metadata without full stats.
	f.StatsDetails = nil
	f.StatsMetadata = &StatsMetadata{Environment: "test"}
	if got, want := marshal(t, FlowStats{Flow: f}), `{"flow":{"id":"orders",`+zero+`,"environment":"test"}}`; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestFlowStatsUnconfigured(t *testing.T) {
	f := NewStatsFlow("nope", Counts{})
	f.StatsDetails = &StatsDetails{Status: StatusUnconfigured, Timeout: 3000, Uptime: "0"}
	want := `{"flow":{"id":"nope","exchangesTotal":0,"exchangesCompleted":0,"exchangesFailed":0,"exchangesPending":0,` +
		`"transactionsTotal":0,"transactionsCompleted":0,"transactionsFailed":0,"transactionsPending":0,` +
		`"status":"unconfigured","timeout":3000,"uptime":"0","uptimeMillis":0,"lastFailed":0,"lastCompleted":0,` +
		`"meanProcessingTime":0,"maxProcessingTime":0,"lastProcessingTime":0}}`
	if got := marshal(t, FlowStats{Flow: f}); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestIntegrationStats(t *testing.T) {
	s := IntegrationStats{Status: StatusStarted, Uptime: "5s", UptimeMillis: 5000, StartedFlows: 2, StartedSteps: 7, MemoryUsage: 12.34, TotalThreads: 9}
	s.SetCounts(Counts{Completed: 3, Failed: 2, Pending: 1}.Plus(Counts{}))
	want := `{"status":"started","uptime":"5s","uptimeMillis":5000,"startedFlows":2,"startedSteps":7,` + basicCounts +
		`,"cpuLoadLastMinute":0,"cpuLoadLast5Minutes":0,"cpuLoadLast15Minutes":0,"memoryUsage":12.34,"totalThreads":9}`
	if got := marshal(t, s); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
