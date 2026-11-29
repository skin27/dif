// Package camel transpiles validated DIF flow graphs into portable Apache Camel
// 4 YAML DSL and Camel XML DSL routes. It depends on neither the DIF engine nor
// live step processors, and never decrypts ENC(...) secrets or emits raw
// credentials.
package camel

// Output formats supported by Export.
const (
	FormatYAML = "camel-yaml"
	FormatXML  = "camel-xml"
)

// Queue/channel URI schemes supported for DIF queue, topic, and deadletter steps.
const (
	QueueSchemeSEDA     = "seda"
	QueueSchemeJMS      = "jms"
	QueueSchemeActiveMQ = "activemq"
)

// Structured warning codes emitted during transpilation.
const (
	CodeUnsupportedStep   = "unsupported-step"
	CodePartialMapping    = "partial-mapping"
	CodeSecretPlaceholder = "secret-placeholder"
	CodeDIFOnlyFeature    = "dif-only-feature"
)

// Options configure Apache Camel transpilation.
type Options struct {
	Format      string // FormatYAML (default) or FormatXML
	QueueScheme string // QueueSchemeSEDA (default), QueueSchemeJMS, or QueueSchemeActiveMQ
	Flow        string // optional: export only the flow with this ID
	Strict      bool   // fail instead of emitting output when any unsupported-step warning occurs
}

// Warning reports a non-fatal transpilation finding without ever exposing secret values.
type Warning struct {
	Flow    string `json:"flow,omitempty"`
	Step    string `json:"step,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Result holds the generated Apache Camel route definition and any warnings.
type Result struct {
	Text     string
	Warnings []Warning
}

// Document is the Camel Route intermediate representation produced by translation
// and consumed by the YAML and XML emitters.
type Document struct {
	Comments     []string
	OnExceptions []OnException
	Routes       []Route
}

// OnException represents a Camel onException handler.
type OnException struct {
	ID                 string
	RouteID            string // owning DIF flow ID (used to scope XML <onException> inside <route>)
	Exceptions         []string
	Handled            *bool
	UseOriginalMessage bool
	Redelivery         *RedeliveryPolicy
	Steps              []Step
}

// RedeliveryPolicy represents Camel redelivery settings on an onException clause.
type RedeliveryPolicy struct {
	MaximumRedeliveries    int
	RedeliveryDelay        int64
	BackOffMultiplier      float64
	MaximumRedeliveryDelay int64
}

// Route represents a single Camel route.
type Route struct {
	ID           string
	Description  string
	From         From
	OnExceptions []OnException // route-scoped onException handlers (e.g. step catch with redelivery)
	Steps        []Step
}

// From is the Camel route consumer endpoint.
type From struct {
	ID  string
	URI string
}

// Expression represents a Camel expression or predicate in a specific language.
type Expression struct {
	Language string // constant, simple, xpath, jsonpath, tokenize, xtokenize, header
	Value    string
}

// Step is a single processor node in the Camel Route IR.
type Step interface {
	camelStep()
}

// ToStep sends the exchange to a Camel endpoint URI.
type ToStep struct {
	ID  string
	URI string
}

func (ToStep) camelStep() {}

// SetBodyStep replaces the exchange body using an expression.
type SetBodyStep struct {
	ID         string
	Expression Expression
}

func (SetBodyStep) camelStep() {}

// SetHeaderStep sets a message header using an expression.
type SetHeaderStep struct {
	ID         string
	Name       string
	Expression Expression
}

func (SetHeaderStep) camelStep() {}

// RemoveHeadersStep removes headers matching a pattern.
type RemoveHeadersStep struct {
	ID             string
	Pattern        string
	ExcludePattern string
}

func (RemoveHeadersStep) camelStep() {}

// LogStep logs a message at the given Camel logging level.
type LogStep struct {
	ID           string
	Message      string
	LoggingLevel string
}

func (LogStep) camelStep() {}

// DelayStep delays processing by an expression (milliseconds).
type DelayStep struct {
	ID         string
	Expression Expression
}

func (DelayStep) camelStep() {}

// ThrottleStep throttles message throughput.
type ThrottleStep struct {
	ID               string
	Expression       Expression
	TimePeriodMillis int64
}

func (ThrottleStep) camelStep() {}

// WhenBranch is one predicate branch inside a ChoiceStep.
type WhenBranch struct {
	Expression Expression
	Steps      []Step
}

// ChoiceStep represents Camel Content-Based Router (choice/when/otherwise).
type ChoiceStep struct {
	ID        string
	When      []WhenBranch
	Otherwise []Step
}

func (ChoiceStep) camelStep() {}

// FilterStep represents Camel Message Filter.
type FilterStep struct {
	ID         string
	Expression Expression
	Steps      []Step
}

func (FilterStep) camelStep() {}

// SplitStep represents Camel Splitter.
type SplitStep struct {
	ID                 string
	Expression         Expression
	ParallelProcessing bool
	Streaming          bool
	Steps              []Step
}

func (SplitStep) camelStep() {}

// AggregateStep represents Camel Aggregator.
type AggregateStep struct {
	ID                 string
	Correlation        Expression
	CompletionSize     int
	CompletionTimeout  int64
	CompletionInterval int64
	Steps              []Step
}

func (AggregateStep) camelStep() {}

// WireTapStep sends a copy of the exchange asynchronously to a tap URI.
type WireTapStep struct {
	ID  string
	URI string
}

func (WireTapStep) camelStep() {}

// MulticastStep fans out a copy of the exchange to static downstream branches.
type MulticastStep struct {
	ID                 string
	ParallelProcessing bool
	Steps              []Step
}

func (MulticastStep) camelStep() {}

// RecipientListStep dispatches exchanges to dynamic endpoints computed by an expression.
type RecipientListStep struct {
	ID                 string
	Expression         Expression
	ParallelProcessing bool
}

func (RecipientListStep) camelStep() {}

// DoCatch is one catch clause inside a DoTryStep.
type DoCatch struct {
	Exceptions []string
	Steps      []Step
}

// DoTryStep wraps one or more steps in Camel doTry/doCatch error handling.
type DoTryStep struct {
	ID      string
	Steps   []Step
	Catches []DoCatch
}

func (DoTryStep) camelStep() {}

// StopStep terminates routing of the current exchange.
type StopStep struct {
	ID string
}

func (StopStep) camelStep() {}

// CommentStep carries a human-readable note (e.g. for an unsupported DIF step in non-strict mode).
type CommentStep struct {
	Text string
}

func (CommentStep) camelStep() {}
