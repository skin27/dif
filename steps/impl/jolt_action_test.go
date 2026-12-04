package impl

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

func assertJSONEqual(t *testing.T, gotStr, wantStr string) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal([]byte(gotStr), &got); err != nil {
		t.Fatalf("unmarshal got %q: %v", gotStr, err)
	}
	if err := json.Unmarshal([]byte(wantStr), &want); err != nil {
		t.Fatalf("unmarshal want %q: %v", wantStr, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("JSON mismatch:\n got %s\nwant %s", gotStr, wantStr)
	}
}

func TestJoltFixtureAndResource(t *testing.T) {
	// Exact spec and input from CB_Jolt.json
	spec := `[
	  {
	    "operation": "shift",
	    "spec": {
	      "sensor_id": "device_id",
	      "data": {
	        "temp": "temperature",
	        "status": "device_status"
	      }
	    }
	  }
	]`
	input := `{
	  "sensor_id": "SN-992",
	  "data": {
	    "temp": 21.5,
	    "status": "ONLINE"
	  }
	}`
	want := `{"device_id":"SN-992","temperature":21.5,"device_status":"ONLINE"}`

	for name, opts := range map[string]map[string]any{
		"template only": {"template": spec},
		"resource only": {"resource": spec},
		"both set":      {"resource": spec, "template": spec},
	} {
		t.Run(name, func(t *testing.T) {
			m := process(t, "jolt", opts, message.New(input))
			if m[message.ContentType] != "application/json" {
				t.Errorf("Content-Type = %v, want application/json", m[message.ContentType])
			}
			assertJSONEqual(t, m[message.Body].(string), want)
		})
	}
}

func TestJoltOperations(t *testing.T) {
	t.Run("shift wildcards arrays constants and self", func(t *testing.T) {
		spec := `[
		  {
		    "operation": "shift",
		    "spec": {
		      "items": {
		        "*": {
		          "name": "products[&1].title",
		          "price": "products[&1].cost"
		        }
		      },
		      "meta": {
		        "*": "tags.&"
		      },
		      "#v1": "version"
		    }
		  }
		]`
		in := `{"items":[{"name":"A","price":10},{"name":"B","price":20}],"meta":{"env":"prod","region":"eu"}}`
		want := `{"products":[{"title":"A","cost":10},{"title":"B","cost":20}],"tags":{"env":"prod","region":"eu"},"version":"v1"}`
		m := process(t, "jolt", map[string]any{"template": spec}, message.New(in))
		assertJSONEqual(t, m[message.Body].(string), want)
	})

	t.Run("chain shift default modify remove cardinality", func(t *testing.T) {
		spec := `[
		  {
		    "operation": "default",
		    "spec": {
		      "status": "active",
		      "role": "member"
		    }
		  },
		  {
		    "operation": "modify-overwrite-beta",
		    "spec": {
		      "upperName": "=toUpper(@(1,name))",
		      "full": "=concat(@(1,name),' (',@(1,role),')')",
		      "total": "=intSum(@(1,scores))",
		      "codeStr": "=toString(@(1,code))",
		      "num": "=toInteger('42')"
		    }
		  },
		  {
		    "operation": "modify-default-beta",
		    "spec": {
		      "status": "=toUpper(@(1,status))",
		      "fallback": "=toLower('KEEP')"
		    }
		  },
		  {
		    "operation": "cardinality",
		    "spec": {
		      "tags": "ONE",
		      "role": "MANY"
		    }
		  },
		  {
		    "operation": "remove",
		    "spec": {
		      "secret": ""
		    }
		  }
		]`
		in := `{"name":"alice","code":7,"scores":[10,20,5],"tags":["first","second"],"secret":"hide"}`
		want := `{
		  "name":"alice",
		  "code":7,
		  "scores":[10,20,5],
		  "tags":"first",
		  "status":"active",
		  "role":["member"],
		  "upperName":"ALICE",
		  "full":"alice (member)",
		  "total":35,
		  "codeStr":"7",
		  "num":42,
		  "fallback":"keep"
		}`
		m := process(t, "jolt", map[string]any{"template": spec}, message.New(in))
		assertJSONEqual(t, m[message.Body].(string), want)
	})
}

func TestJoltErrors(t *testing.T) {
	wantInvalid(t, stepdef.Action, "jolt", nil, "set one of the options resource")
	wantInvalid(t, stepdef.Action, "jolt", map[string]any{"template": "not-json"}, "invalid Jolt specification")
	wantInvalid(t, stepdef.Action, "jolt", map[string]any{"template": "[]"}, "at least one operation")
	wantInvalid(t, stepdef.Action, "jolt", map[string]any{"template": `[{"operation":"unknown","spec":{}}]`}, "unsupported operation")

	p := mustProcessor(t, stepdef.Action, "jolt", map[string]any{"template": `[{"operation":"shift","spec":{"a":"b"}}]`}).(stepdef.ActionProcessor)
	if _, err := p.Process(t.Context(), message.New("not json")); err == nil || !strings.Contains(err.Error(), "body is not JSON") {
		t.Errorf("non-JSON body: err = %v", err)
	}
}
