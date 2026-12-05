package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dif/api"
	"dif/internal/catalogdocs"
	"dif/internal/suggest"
	stepdef "dif/steps/definition"
)

// --- 1. dif_catalog_list ---

type catalogListArgs struct {
	Tier  string `json:"tier"`
	Kind  string `json:"kind"`
	Query string `json:"query"`
}

type catalogListEntry struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Tier         string `json:"tier"`
	Pattern      string `json:"pattern,omitempty"`
	Description  string `json:"description"`
	ExampleCount int    `json:"exampleCount"`
}

type catalogListResponse struct {
	Steps []catalogListEntry `json:"steps"`
}

func (s *Server) toolCatalogList(raw json.RawMessage) (any, error) {
	var args catalogListArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Tier != "" && args.Tier != api.TierCore && args.Tier != api.TierExtended {
		return nil, fmt.Errorf("tier must be %q or %q, got %q", api.TierCore, api.TierExtended, args.Tier)
	}
	validKinds := []string{stepdef.Source, stepdef.Action, stepdef.Router, stepdef.Sink}
	if args.Kind != "" && !slices.Contains(validKinds, args.Kind) {
		return nil, fmt.Errorf("kind must be one of %s, got %q", strings.Join(validKinds, ", "), args.Kind)
	}

	q := strings.ToLower(strings.TrimSpace(args.Query))
	items := []catalogListEntry{}
	for _, step := range api.StepCatalog() {
		if step.AliasOf != "" {
			continue
		}
		if args.Tier != "" && step.Tier != args.Tier {
			continue
		}
		if args.Kind != "" && step.Kind != args.Kind {
			continue
		}
		if q != "" && !stepMatchesQuery(step, q) {
			continue
		}
		items = append(items, catalogListEntry{
			Name:         step.Name,
			Kind:         step.Kind,
			Tier:         step.Tier,
			Pattern:      step.Pattern,
			Description:  catalogdocs.FirstSentence(step.Description),
			ExampleCount: len(step.Examples),
		})
	}
	return catalogListResponse{Steps: items}, nil
}

func stepMatchesQuery(s api.StepInfo, q string) bool {
	if strings.Contains(strings.ToLower(s.Name), q) ||
		strings.Contains(strings.ToLower(s.Pattern), q) ||
		strings.Contains(strings.ToLower(s.Title), q) ||
		strings.Contains(strings.ToLower(s.Description), q) {
		return true
	}
	for _, a := range s.Aliases {
		if strings.Contains(strings.ToLower(a), q) {
			return true
		}
	}
	return false
}

// --- 2. dif_catalog_get ---

type catalogGetArgs struct {
	Name string `json:"name"`
}

type catalogGetResponse struct {
	Name  string         `json:"name"`
	Steps []api.StepInfo `json:"steps"`
}

func (s *Server) toolCatalogGet(raw json.RawMessage) (any, error) {
	var args catalogGetArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	catalog := api.StepCatalog()
	var matched []api.StepInfo
	var allNames []string
	seen := map[string]bool{}
	for _, step := range catalog {
		if !seen[step.Name] {
			seen[step.Name] = true
			allNames = append(allNames, step.Name)
		}
		if step.Name == name {
			matched = append(matched, step)
		}
	}
	if len(matched) == 0 {
		msg := fmt.Sprintf("step %q not found", name)
		if hints := suggest.Closest(name, allNames, 3); len(hints) > 0 {
			msg += "; did you mean " + strings.Join(hints, " or ") + "?"
		}
		return nil, errors.New(msg)
	}
	return catalogGetResponse{Name: name, Steps: matched}, nil
}
