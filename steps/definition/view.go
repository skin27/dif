package definition

// ViewsBinding is the node binding under which a loader puts the views a step
// may refer to, a map[string]View by the name the step uses (for a view of an
// imported document, <namespace>:<name>).
const ViewsBinding = "dif.internal.views"

// ViewReaderBinding is an optional parameter carrying a ViewReader directly
// (used by tests or callers without a channel runtime).
const ViewReaderBinding = "dif.internal.viewReader"

// View is a materialized view that a program declares in dil.core.views. Name
// is its canonical name in the runtime (without import namespace prefix).
type View struct {
	Name    string
	Flow    string
	Step    string
	Status  string
	Start   string
	Durable bool
	MaxKeys int
}

// ViewQuery selects, orders and bounds rows from a materialized view.
type ViewQuery struct {
	Where string `json:"where,omitempty"`
	Sort  string `json:"sort,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// ViewReader reads rows from materialized views in a runtime. Implementations
// must return fresh copies so callers cannot mutate view state.
type ViewReader interface {
	Get(view, key string) (map[string]any, bool, error)
	List(view string) ([]map[string]any, error)
	Query(view string, q ViewQuery) ([]map[string]any, error)
}
