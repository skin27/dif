package mcp

import (
	"fmt"
	"strings"

	"dif/api"
	"dif/internal/catalogdocs"
)

const (
	uriLanguageDIL = "dif://language/dil"
	uriCatalogCore = "dif://catalog/core"
	uriStepPrefix  = "dif://step/"
	mimeMarkdown   = "text/markdown"
)

func (s *Server) listResources() ResourcesListResult {
	resources := []Resource{
		{
			URI:         uriLanguageDIL,
			Name:        "DIL Language Guide",
			Description: "Concise syntax and core constructs guide for the .dil integration language.",
			MimeType:    mimeMarkdown,
		},
		{
			URI:         uriCatalogCore,
			Name:        "Core Step Catalog",
			Description: "Overview table of core-tier DIF steps with patterns, kinds, and example counts.",
			MimeType:    mimeMarkdown,
		},
	}

	seen := map[string]bool{}
	for _, step := range api.StepCatalog() {
		if step.AliasOf != "" || seen[step.Name] {
			continue
		}
		seen[step.Name] = true
		resources = append(resources, Resource{
			URI:         uriStepPrefix + step.Name,
			Name:        "Step: " + step.Name,
			Description: catalogdocs.FirstSentence(step.Description),
			MimeType:    mimeMarkdown,
		})
	}
	return ResourcesListResult{Resources: resources}
}

func (s *Server) listResourceTemplates() ResourceTemplatesListResult {
	return ResourceTemplatesListResult{
		ResourceTemplates: []ResourceTemplate{
			{
				URITemplate: uriStepPrefix + "{name}",
				Name:        "DIF Step Documentation",
				Description: "Full Markdown reference for any registered DIF step, including options, capabilities, effects, and runnable .dil examples.",
				MimeType:    mimeMarkdown,
			},
		},
	}
}

// readResource reads one resource; a URI that names none is answered with
// notFoundCode, which depends on the era of the request.
func (s *Server) readResource(uri string, notFoundCode int) (ResourceReadResult, *RPCError) {
	switch {
	case uri == uriLanguageDIL:
		return ResourceReadResult{
			Contents: []ResourceContents{{
				URI:      uri,
				MimeType: mimeMarkdown,
				Text:     dilLanguageGuide,
			}},
		}, nil
	case uri == uriCatalogCore:
		return ResourceReadResult{
			Contents: []ResourceContents{{
				URI:      uri,
				MimeType: mimeMarkdown,
				Text:     catalogdocs.CoreOverview(api.StepCatalog()),
			}},
		}, nil
	case strings.HasPrefix(uri, uriStepPrefix):
		name := strings.TrimPrefix(uri, uriStepPrefix)
		if name == "" || strings.Contains(name, "/") {
			return ResourceReadResult{}, &RPCError{
				Code:    notFoundCode,
				Message: fmt.Sprintf("resource not found: %s", uri),
			}
		}
		page, ok := catalogdocs.StepPageByName(api.StepCatalog(), name)
		if !ok {
			return ResourceReadResult{}, &RPCError{
				Code:    notFoundCode,
				Message: fmt.Sprintf("unknown step %q in resource %s", name, uri),
			}
		}
		return ResourceReadResult{
			Contents: []ResourceContents{{
				URI:      uri,
				MimeType: mimeMarkdown,
				Text:     page,
			}},
		}, nil
	default:
		return ResourceReadResult{}, &RPCError{
			Code:    notFoundCode,
			Message: fmt.Sprintf("resource not found: %s", uri),
		}
	}
}

// dilLanguageGuide uses « as a placeholder for Markdown backticks inside a raw
// Go string literal.
var dilLanguageGuide = strings.ReplaceAll(`# DIF Integration Language (.dil) Guide

DIL text («.dil») is the human- and AI-friendly syntax for DIF integration programs. Every «.dil» file compiles to the canonical DIL JSON model and is checked by the same schema validator, static flow checker («flowcheck»), capability auditor, and hermetic test runner.

## Lexical Basics

- **Comments**: «#» to end of line.
- **Strings**: «"..."» or «'...'» on one line; raw multi-line strings use backticks ««...»» (ideal for JSON/XML literals, JSON Schemas, and «difmap/1» expressions).
- **Values**: JSON-typed («"text"», «42», «3.14», «true», «false», «null», «[...]», «{...}»). Text options must be quoted.
- **Identifiers & URIs**: words allow letters, digits, and «_ - . : / @ + * ? = & % ~ ! $» (e.g. «rest», «queue:orders», «https:/rates»). Quote names containing spaces or «#».
- **Commas** between options, fields, and list elements are optional.

## Top-Level Constructs

- «import "shared.dil" as shared» — import another local «.dil» or «.json» document.
- «integration <id>(headers: "scoped") { flow ... }» — group flows and set default «headers» policy.
- «flow <id>(name: "...", headers: "scoped", concurrency: 4, partitionBy: "${header.key}") { ... }» — define a message flow. «history: false» keeps a flow out of the message history, «history: true» puts it in when the service records only marked flows. «resume: true» makes a message that a durable queue delivers again continue after the last step that completed, instead of at the first step; it needs the message history.
- «message <name> { body: "...", header Content-Type: "application/json" }» — named message fixture; headers may use «header Key: simple "${...}"».
- «format <name> { mediaType: "application/json", schemaRef: "MySchema" }» — named payload format.
- «resource <name> { content: «...» }» — inline JSON Schema, template, or static resource.
- «map <name> { input: "In", output: "Out", language: "difmap/1", expression: «...» }» — typed data mapping.
- «service <name> { exchangePattern: "InOut", input: {format: "In"}, output: {format: "Out"} }» — typed internal service contract.
- «connection <id> { type: "https", url: "https://api.example" }» — named endpoint connection.
- «store <name> { durable: false, ttl: 60000, maxKeys: 10000 }» — key-value store («store:<name>» / «${store:<name>:<key>}»).
- «function», «processor», «interceptor» — reusable functions, custom action templates, and pointcut interceptors.
- «test "<description>" { flow: "...", input: {...}, mocks: [...], expect: {...} }» — hermetic declarative test.

## Flows, Steps & Type Inference

Steps are chained with «->» and named with «as <id>»:

«««text
flow orders(headers: "scoped") {
  rest(method: "post", path: "/orders") as in
    -> setheader(name: "X-Order", language: "jsonpath", value: "$.id") as tag
    -> queue:orders as out
}
«««

Step types are inferred automatically:
1. First step in a flow chain: **source**.
2. Step followed by «{ ... }» branch block: **router**.
3. Last step in a chain: **sink**.
4. Any other step: **action**.

Prefix a step with «source», «action», «router», or «sink» to override inference (e.g. «-> sink file(...) -> log»).

## Routers & Branches

A router ends its chain with a «{ ... }» block of branches («rule [language "expr"] -> chain»). Use «_» for a branch without a rule (e.g. «recipient», «wiretap», «enrich», or «split» continuations):

«««text
flow route-orders {
  rest(method: "post", path: "/orders") as in
    -> content as by-type {
         when simple "${header.type} == 'rush'" -> queue:rush as rush
         otherwise -> queue:standard as standard
       }
}
«««

## Error Handling («catch» and «on error»)

Attach «catch» directly to a step for step-local retries/fallback, and «on error» inside a flow for flow-level handlers. Precedence is: **step «catch» first, then flow «on error» handlers in order**.

«««text
flow charge-order(headers: "scoped") {
  rest(method: "post", path: "/charge") as in
    -> https:/charge(connection: "payments", httpMethod: "POST") as charge
         catch(maximumRedeliveries: 3, redeliveryDelay: 250) {
           queue:failed-charges as dlq
         }
    -> passthrough as done

  on error(errorClass: "*FaultError") as fault {
    setbody(language: "simple", expression: "${header.error.body}") -> passthrough
  }
}
«««

## Security & Exchange Options

- **Scoped headers**: Set «headers: "scoped"» on a «flow» or «integration» so inbound wire headers («Authorization», «Cookie», etc.) are not forwarded to outbound «https»/«rest» calls unless listed in «forwardHeaders: ["X-Request-Id"]».
- **Endpoint exchange**: Set «exchange: "one-way"» or «"request-reply"» on endpoints that support both («rest», «https», «flowlink», «queue»). Avoid legacy mid-flow «setoneway» / «setrequestreply».

## Declarative Hermetic Tests («test»)

Tests run in an empty capability sandbox: live sources are bypassed, mocked external steps are substituted without contacting external systems, and unmocked external capabilities are rejected.

«««text
test "rush order routes to rush queue" {
  flow: "route-orders"
  input: {body: «{"id":"A-1"}», headers: {type: "rush"}}
  mocks: [{step: "rush", called: 1}, {step: "standard", called: 0}]
  expect: {status: "ok", trailContains: ["rush"]}
}
«««

Mock fields: «step» (required), «body», «headers», «error», «called».
Expect fields: «status» («"ok"», «"handled"», «"error"»), «body», «bodyContains», «headers», «trailContains», «errorContains».

## Recommended Authoring Workflow

1. Discover steps with «dif_catalog_list» (start with «tier: "core"») and read full specs/examples via «dif_catalog_get» or «dif://step/<name>».
2. Validate drafts with «dif_validate» (use «strict: true» and capability policy options to audit security).
3. Explain any diagnostic code with «dif_explain».
4. Verify behavior hermetically with «dif_test» and inspect per-step diffs with «dif_trace».
`, "«", "`")
