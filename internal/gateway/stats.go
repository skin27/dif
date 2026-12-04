package gateway

// FlowStats is the answer to a stats call of a flow, and an element of the
// stats of several flows, as the Assimbly gateway has it.
type FlowStats struct {
	Flow StatsFlow `json:"flow"`
}

// StatsFlow is the flow of a FlowStats: its id and counts, then its details
// when the call asks for full stats, then its metadata when it asks for
// those. The keys come in the order the Assimbly gateway writes them.
type StatsFlow struct {
	ID                    string `json:"id"`
	ExchangesTotal        int64  `json:"exchangesTotal"`
	ExchangesCompleted    int64  `json:"exchangesCompleted"`
	ExchangesFailed       int64  `json:"exchangesFailed"`
	ExchangesPending      int64  `json:"exchangesPending"`
	TransactionsTotal     int64  `json:"transactionsTotal"`
	TransactionsCompleted int64  `json:"transactionsCompleted"`
	TransactionsFailed    int64  `json:"transactionsFailed"`
	TransactionsPending   int64  `json:"transactionsPending"`
	*StatsDetails                // nil: not written
	*StatsMetadata               // nil: not written
}

// StatsDetails are the full stats of a flow. Times are epoch milliseconds,
// 0 for never; durations are whole milliseconds.
type StatsDetails struct {
	Status             string `json:"status"`
	Timeout            int64  `json:"timeout"`
	Uptime             string `json:"uptime"`
	UptimeMillis       int64  `json:"uptimeMillis"`
	LastFailed         int64  `json:"lastFailed"`
	LastCompleted      int64  `json:"lastCompleted"`
	MeanProcessingTime int64  `json:"meanProcessingTime"`
	MaxProcessingTime  int64  `json:"maxProcessingTime"`
	LastProcessingTime int64  `json:"lastProcessingTime"`
}

// StatsMetadata is the metadata of a flow, in the order of the Assimbly
// gateway (by name); a value the flow does not have is left out.
type StatsMetadata struct {
	Environment string `json:"environment,omitempty"`
	Name        string `json:"name,omitempty"`
	Tenant      string `json:"tenant,omitempty"`
	Version     string `json:"version,omitempty"`
}

// Counts are the messages of a flow: those that completed, failed and are
// still in flight. The total is completed plus failed, as Camel counts it.
type Counts struct {
	Completed, Failed, Pending int64
}

// Plus returns the sum of c and o.
func (c Counts) Plus(o Counts) Counts {
	return Counts{c.Completed + o.Completed, c.Failed + o.Failed, c.Pending + o.Pending}
}

// NewStatsFlow returns the stats of the flow id with counts c. DIF counts a
// message once per flow, not once per step, so its exchanges are its
// transactions.
func NewStatsFlow(id string, c Counts) StatsFlow {
	total := c.Completed + c.Failed
	return StatsFlow{ID: id,
		ExchangesTotal: total, ExchangesCompleted: c.Completed, ExchangesFailed: c.Failed, ExchangesPending: c.Pending,
		TransactionsTotal: total, TransactionsCompleted: c.Completed, TransactionsFailed: c.Failed, TransactionsPending: c.Pending}
}

// IntegrationStats is the answer to the stats call of the gateway itself.
// DIF has no load average: the cpuLoad keys are 0.
type IntegrationStats struct {
	Status                string  `json:"status"`
	Uptime                string  `json:"uptime"`
	UptimeMillis          int64   `json:"uptimeMillis"`
	StartedFlows          int     `json:"startedFlows"`
	StartedSteps          int     `json:"startedSteps"`
	ExchangesTotal        int64   `json:"exchangesTotal"`
	ExchangesCompleted    int64   `json:"exchangesCompleted"`
	ExchangesFailed       int64   `json:"exchangesFailed"`
	ExchangesPending      int64   `json:"exchangesPending"`
	TransactionsTotal     int64   `json:"transactionsTotal"`
	TransactionsCompleted int64   `json:"transactionsCompleted"`
	TransactionsFailed    int64   `json:"transactionsFailed"`
	TransactionsPending   int64   `json:"transactionsPending"`
	CPULoadLastMinute     float64 `json:"cpuLoadLastMinute"`
	CPULoadLast5Minutes   float64 `json:"cpuLoadLast5Minutes"`
	CPULoadLast15Minutes  float64 `json:"cpuLoadLast15Minutes"`
	MemoryUsage           float64 `json:"memoryUsage"` // percent, at most two decimals
	TotalThreads          int     `json:"totalThreads"`
}

// SetCounts sets the exchanges and transactions of s to c.
func (s *IntegrationStats) SetCounts(c Counts) {
	f := NewStatsFlow("", c)
	s.ExchangesTotal, s.ExchangesCompleted, s.ExchangesFailed, s.ExchangesPending = f.ExchangesTotal, f.ExchangesCompleted, f.ExchangesFailed, f.ExchangesPending
	s.TransactionsTotal, s.TransactionsCompleted, s.TransactionsFailed, s.TransactionsPending = f.TransactionsTotal, f.TransactionsCompleted, f.TransactionsFailed, f.TransactionsPending
}
