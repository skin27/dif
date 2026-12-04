package impl

import (
	"strings"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

func TestJSONataFixtureAndResource(t *testing.T) {
	// Exact query, inBody, and input from CB_Jsonata.json
	query := `{
  "orderNummer": bestelling.id,
  "klant": $uppercase(bestelling.klant.naam),
  "isBelangrijk": bestelling.klant.type = "Premium" ? true : false,
  "artikelen": bestelling.producten.{
    "omschrijving": naam,
    "subtotaal": prijs * aantal
  },
  "totaal": $sum(bestelling.producten.(prijs * aantal))
}`
	input := `{
  "bestelling": {
    "id": "B123",
    "klant": { "naam": "Jan Jansen", "type": "Premium" },
    "producten": [
      { "naam": "Laptop", "prijs": 999, "aantal": 1 },
      { "naam": "Muis", "prijs": 25, "aantal": 2 }
    ]
  }
}`
	want := `{
  "orderNummer": "B123",
  "klant": "JAN JANSEN",
  "isBelangrijk": true,
  "artikelen": [
    {"omschrijving": "Laptop", "subtotaal": 999},
    {"omschrijving": "Muis", "subtotaal": 50}
  ],
  "totaal": 1049
}`

	for name, opts := range map[string]map[string]any{
		"query only":    {"query": query},
		"resource only": {"resource": query},
		"fixture opts":  {"resource": query, "query": query, "inBody": input},
	} {
		t.Run(name, func(t *testing.T) {
			m := process(t, "jsonata", opts, message.New(input))
			if m[message.ContentType] != "application/json" {
				t.Errorf("Content-Type = %v, want application/json", m[message.ContentType])
			}
			assertJSONEqual(t, m[message.Body].(string), want)
		})
	}
}

func TestJSONataUndefinedAndErrors(t *testing.T) {
	m := process(t, "jsonata", map[string]any{"query": "missing.field"}, message.New(`{"a":1}`))
	if m[message.Body] != "null" {
		t.Errorf("undefined result = %v, want null", m[message.Body])
	}

	wantInvalid(t, stepdef.Action, "jsonata", nil, "set one of the options resource")
	wantInvalid(t, stepdef.Action, "jsonata", map[string]any{"query": "a + * b"}, "invalid JSONata expression")

	p := mustProcessor(t, stepdef.Action, "jsonata", map[string]any{"query": "a"}).(stepdef.ActionProcessor)
	if _, err := p.Process(t.Context(), message.New("not json")); err == nil || !strings.Contains(err.Error(), "body is not JSON") {
		t.Errorf("non-JSON body: err = %v", err)
	}
}
