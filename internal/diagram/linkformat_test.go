package diagram

import (
	"strings"
	"testing"

	"dif/api"
)

func TestDiagramLinkFormats(t *testing.T) {
	src := `format OrderIn { mediaType: "application/json" }

flow typed {
  rest(method: "post", path: "/orders") as in
    -[OrderIn]-> content as route {
      when simple "${header.secret} == 'pw123'" -[json]-> passthrough as rush
      otherwise -[text]-> passthrough as std
    }
}
`
	info := inspect(t, api.ProgramSource{Name: "typed.dil", Data: []byte(src)})
	res, err := Mermaid(info, Options{})
	if err != nil {
		t.Fatalf("Mermaid failed: %v", err)
	}
	for _, want := range []string{
		`-->|"OrderIn"|`,
		`-->|"when simple · json"|`,
		`-->|"otherwise · text"|`,
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("diagram missing %s:\n%s", want, res.Text)
		}
	}
	if strings.Contains(res.Text, "pw123") || strings.Contains(res.Text, "header.secret") {
		t.Fatalf("diagram leaked expression or value:\n%s", res.Text)
	}
}
