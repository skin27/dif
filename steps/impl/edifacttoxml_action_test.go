package impl

import (
	"strings"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

const sampleIFTMIN = "UNA:+.? '\n" +
	"UNB+UNOA:2+8714252014808::14+8714252011517::14+130402:1219+24535'\n" +
	"UNH+24546+IFTMIN:D:96A:UN'\n" +
	"BGM+340+347605+9'\n" +
	"DTM+137:20130402:102'\n" +
	"TSR+11++N'\n" +
	"FTX+DEL+++EXACT DONDERDAG 4.4 TUSSEN 8.15-12.00 UUR:AFLEVEREN'\n" +
	"NAD+CZ+++DUMMY WIRE & CABLE B.V.+INDUSTRIEGEBIED?: 1234:VOORBEELDWEG 10+AMSTERDAM++1234 AB+670'\n" +
	"CTA+IC+:JANE DOE'\n" +
	"COM+?+31(0)12 3456789:TE'\n" +
	"UNT+98126+24546'\n" +
	"UNZ+1+24535'"

func TestEDIFACTToXMLAndRoundTrip(t *testing.T) {
	m := message.New(sampleIFTMIN)
	m["keep"] = "yes"
	out := process(t, "edifacttoxml", map[string]any{"edifactType": "d96a"}, m)
	if out[message.ContentType] != "application/xml" {
		t.Errorf("Content-Type = %v, want application/xml", out[message.ContentType])
	}
	if out["keep"] != "yes" {
		t.Errorf("header keep = %v, want yes", out["keep"])
	}
	xmlStr, _ := out[message.Body].(string)
	for _, want := range []string{
		`<env:unEdifact xmlns:env="urn:org.milyn.edi.unedifact.v41">`,
		`<UNB><e1><c1>UNOA</c1><c2>2</c2></e1><e2><c1>8714252014808</c1><c2/><c3>14</c3></e2>`,
		`<env:interchangeMessage><UNH><e1>24546</e1><e2><c1>IFTMIN</c1><c2>D</c2><c3>96A</c3><c4>UN</c4></e2></UNH>`,
		`<TSR><e1>11</e1><e2/><e3>N</e3></TSR>`,
		`<e4>DUMMY WIRE &amp; CABLE B.V.</e4><e5><c1>INDUSTRIEGEBIED: 1234</c1><c2>VOORBEELDWEG 10</c2></e5>`,
		`<CTA><e1>IC</e1><e2><c1/><c2>JANE DOE</c2></e2></CTA>`,
		`<COM><e1><c1>+31(0)12 3456789</c1><c2>TE</c2></e1></COM>`,
		`<UNT><e1>98126</e1><e2>24546</e2></UNT></env:interchangeMessage>`,
		`<UNZ><e1>1</e1><e2>24535</e2></UNZ></env:unEdifact>`,
	} {
		if !strings.Contains(xmlStr, want) {
			t.Errorf("XML missing %q:\n%s", want, xmlStr)
		}
	}

	// Round-trip through xmltoedifact must reconstruct the exact EDIFACT interchange.
	rt := process(t, "xmltoedifact", map[string]any{"edifactType": "d96a"}, message.New(xmlStr))
	wantEDIFACT := strings.ReplaceAll(strings.TrimPrefix(sampleIFTMIN, "UNA:+.? '\n"), "\n", "")
	if rt[message.Body] != wantEDIFACT {
		t.Errorf("round-trip mismatch:\n got %v\nwant %s", rt[message.Body], wantEDIFACT)
	}
}

func TestEDIFACTToXMLCustomUNAAndEscapes(t *testing.T) {
	// Custom delimiters: comp=';', elem='*', dec='.', rel='!', reserved=' ', seg='~'
	edi := "UNA;*.! ~BGM*1*it!~s*a!;b;c!*d!!e~"
	out := process(t, "edifacttoxml", nil, message.New(edi))
	got, _ := out[message.Body].(string)
	want := `<BGM><e1>1</e1><e2>it~s</e2><e3><c1>a;b</c1><c2>c*d!e</c2></e3></BGM>`
	if !strings.Contains(got, want) {
		t.Errorf("got %s, want containing %s", got, want)
	}
}

func TestEDIFACTToXMLMultipleMessagesAndNoUNA(t *testing.T) {
	edi := "UNB+UNOA:2'UNH+1'BGM+380'UNT+2+1'UNH+2'BGM+381'UNT+2+2'UNZ+2'"
	out := process(t, "edifacttoxml", nil, message.New(edi))
	got, _ := out[message.Body].(string)
	if strings.Count(got, "<env:interchangeMessage>") != 2 || strings.Count(got, "</env:interchangeMessage>") != 2 {
		t.Errorf("expected 2 interchangeMessage envelopes, got:\n%s", got)
	}
}

func TestEDIFACTToXMLErrors(t *testing.T) {
	p := mustProcessor(t, stepdef.Action, "edifacttoxml", nil).(stepdef.ActionProcessor)
	for body, want := range map[string]string{
		"":            "empty EDIFACT body",
		"   \r\n":     "empty EDIFACT body",
		"UNA:+.":      "invalid UNA service string advice",
		"UNA:+.? '\n": "no EDIFACT segments found",
		"not-edifact": "invalid EDIFACT segment tag",
		"<xml/>":      "invalid EDIFACT segment tag",
	} {
		if _, err := p.Process(t.Context(), message.New(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want containing %q", body, err, want)
		}
	}
	wantInvalid(t, stepdef.Action, "edifacttoxml", map[string]any{"unknown": "x"}, "unknown option")
}
