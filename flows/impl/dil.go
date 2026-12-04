// Package impl converts DIL (Data Integration Language) JSON into the flow model.
package impl

import (
	"bytes"
	"encoding/json"
)

// The structs below cover only the DIL fields the MVP reads; everything else is ignored.

type dilDoc struct {
	DIL struct {
		Imports struct {
			Import oneOrMany[Import] `json:"import"`
		} `json:"imports"`
		Integrations struct {
			Integration oneOrMany[dilIntegration] `json:"integration"`
		} `json:"integrations"`
		Core struct {
			Functions struct {
				Function oneOrMany[dilFunction] `json:"function"`
			} `json:"functions"`
			Processors struct {
				Processor oneOrMany[dilProcessor] `json:"processor"`
			} `json:"processors"`
			Interceptors struct {
				Interceptor oneOrMany[dilInterceptor] `json:"interceptor"`
			} `json:"interceptors"`
			Formats struct {
				Format oneOrMany[dilFormat] `json:"format"`
			} `json:"formats"`
			Maps struct {
				Map oneOrMany[dilMap] `json:"map"`
			} `json:"maps"`
			Services struct {
				Service oneOrMany[dilService] `json:"service"`
			} `json:"services"`
			Messages struct {
				Message oneOrMany[dilMessage] `json:"message"`
			} `json:"messages"`
			Resources struct {
				Resource oneOrMany[dilResource] `json:"resource"`
			} `json:"resources"`
			Connections struct {
				Connection oneOrMany[dilConnection] `json:"connection"`
			} `json:"connections"`
			Stores struct {
				Store oneOrMany[dilStore] `json:"store"`
			} `json:"stores"`
			Views struct {
				View oneOrMany[dilView] `json:"view"`
			} `json:"views"`
			Tests struct {
				Test oneOrMany[dilTest] `json:"test"`
			} `json:"tests"`
		} `json:"core"`
	} `json:"dil"`
}

type dilIntegration struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Version     any    `json:"version"`
	Headers     any    `json:"headers,omitempty"`     // the default of its flows' options.headers
	Concurrency any    `json:"concurrency,omitempty"` // the default of its flows' options.concurrency
	Tenant      string `json:"tenant,omitempty"`      // the default of its flows' options.tenant
	Environment string `json:"environment,omitempty"` // the default of its flows' options.environment
	Steps       struct {
		Step oneOrMany[dilStep] `json:"step,omitempty"`
	} `json:"steps,omitempty"`
	Flows struct {
		Flow oneOrMany[dilFlow] `json:"flow"`
	} `json:"flows"`
}

type dilFlow struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Options struct {
		InputMessage string `json:"inputMessage,omitempty"`
		Service      string `json:"service,omitempty"`
		Tenant       string `json:"tenant"`
		Environment  string `json:"environment"`
		Version      any    `json:"version"` // a number or a text
		Concurrency  any    `json:"concurrency,omitempty"`
		PartitionBy  string `json:"partitionBy,omitempty"`
		Headers      any    `json:"headers,omitempty"`  // "open" (the default) or "scoped"
		History      any    `json:"history,omitempty"`  // true or false: record the flow in the message history
		Resume       any    `json:"resume,omitempty"`   // true or false: continue a redelivered message where it got to
		Rollback     any    `json:"rollback,omitempty"` // "auto" or "manual": compensating rollback mode
	} `json:"options"`
	Steps struct {
		Step oneOrMany[dilStep] `json:"step"`
	} `json:"steps"`
}

type dilStep struct {
	ID         string           `json:"id"`
	Type       string           `json:"type"`
	URI        string           `json:"uri"`
	Options    map[string]any   `json:"options"`
	Compensate *dilCompensation `json:"compensate,omitempty"`
	Blocks     *dilBlocks       `json:"blocks,omitempty"`
	Links      struct {
		Link oneOrMany[dilLink] `json:"link"`
	} `json:"links"`
	// Internal fields set by interceptor weaving and integration inheritance so
	// resolved graphs survive FlowPlan serialization.
	Measure         bool     `json:"measure,omitempty"`
	AfterLinks      []string `json:"afterLinks,omitempty"`
	ErrorLinks      []string `json:"errorLinks,omitempty"`
	WovenOut        bool     `json:"wovenOut,omitempty"`
	FromIntegration bool     `json:"fromIntegration,omitempty"`
	// BlockErrorLinks are the onError observer links of the steps of the block
	// that the step calls, per step of the block. Weaving sets them and the
	// expansion of the call, in the same pass, hands them out: never serialized.
	BlockErrorLinks [][]string `json:"-"`
}

type dilCompensation struct {
	ID      string         `json:"id,omitempty"`
	Options map[string]any `json:"options,omitempty"`
	Link    string         `json:"link"`
}

type dilBlocks struct {
	Block oneOrMany[dilBlock] `json:"block,omitempty"`
}

type dilBlock struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

type dilLink struct {
	ID         string `json:"id"`
	Bound      string `json:"bound"`
	Rule       string `json:"rule"`             // a router's outbound link: its role, such as "wiretap"
	Language   string `json:"language"`         // a router's outbound link: language of expression
	Expression string `json:"expression"`       // a router's outbound link: its condition
	Format     string `json:"format,omitempty"` // optional link format (built-in family or dil.core.formats name)
}

type dilMessage struct {
	Name    string `json:"name"`
	Body    any    `json:"body"`
	Headers struct {
		Header oneOrMany[dilHeader] `json:"header"`
	} `json:"headers"`
}

// dilResource is a named text, such as a JSON Schema or a template, that steps
// refer to as <scheme>:ref:<name>.
type dilResource struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

type dilHeader struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Language string `json:"language"`
}

// oneOrMany decodes either a single JSON object or an array of them.
// DIL JSON is converted from XML, where a single child element becomes an object.
type oneOrMany[T any] []T

func (s *oneOrMany[T]) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		*s = nil
		return nil
	}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		return json.Unmarshal(data, (*[]T)(s))
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = []T{v}
	return nil
}
