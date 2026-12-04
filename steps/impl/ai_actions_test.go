package impl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

func TestOpenAIAction(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Hei verden!"}}]}`))
	})

	m := message.New("Translate: Hello world")
	m["lang"] = "Norwegian"
	out := process(t, "openai", map[string]any{
		"apiKey":             "sk-test-123",
		"model":              "gpt-4o-mini",
		"systemMessage":      "Translate to ${header.lang}",
		"temperature":        0.3,
		"baseUrl":            srv.URL,
		"trustStoreFile":     testTrustStore,
		"trustStorePassword": testPassword,
	}, m)

	if out[message.Body] != "Hei verden!" {
		t.Fatalf("body = %v, want Hei verden!", out[message.Body])
	}
	if gotAuth != "Bearer sk-test-123" {
		t.Errorf("Authorization = %q, want Bearer sk-test-123", gotAuth)
	}
	if gotBody["model"] != "gpt-4o-mini" || gotBody["temperature"] != 0.3 {
		t.Errorf("request body = %v", gotBody)
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want 2", msgs)
	}
	sys := msgs[0].(map[string]any)
	usr := msgs[1].(map[string]any)
	if sys["role"] != "system" || sys["content"] != "Translate to Norwegian" || usr["role"] != "user" || usr["content"] != "Translate: Hello world" {
		t.Errorf("messages = %v", msgs)
	}
}

func TestGeminiChatActions(t *testing.T) {
	for _, step := range []string{"langchain4jchat", "springaichat"} {
		t.Run(step, func(t *testing.T) {
			var gotKey, gotPath string
			var gotBody map[string]any
			srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				gotKey = r.Header.Get("x-goog-api-key")
				gotPath = r.URL.Path
				_ = json.NewDecoder(r.Body).Decode(&gotBody)
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":"},{"text":"true}"}]}}]}`))
			})

			out := process(t, step, map[string]any{
				"apiKey":             "gem-key",
				"model":              "gemini-3-flash-preview",
				"systemMessage":      "Give output in json",
				"temperature":        0.7,
				"baseUrl":            srv.URL,
				"routeId":            "r1",
				"trustStoreFile":     testTrustStore,
				"trustStorePassword": testPassword,
			}, message.New("ping"))

			if out[message.Body] != `{"ok":true}` {
				t.Fatalf("body = %v, want {\"ok\":true}", out[message.Body])
			}
			if gotKey != "gem-key" {
				t.Errorf("x-goog-api-key = %q, want gem-key", gotKey)
			}
			if gotPath != "/v1beta/models/gemini-3-flash-preview:generateContent" {
				t.Errorf("path = %q", gotPath)
			}
			sysInstr, _ := gotBody["systemInstruction"].(map[string]any)
			genCfg, _ := gotBody["generationConfig"].(map[string]any)
			if sysInstr == nil || genCfg == nil || genCfg["temperature"] != 0.7 {
				t.Errorf("request body = %v", gotBody)
			}
		})
	}
}

func TestLangchain4jAgentMemoryMultiTurn(t *testing.T) {
	var mu sync.Mutex
	var received [][]map[string]any

	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Contents []map[string]any `json:"contents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		received = append(received, req.Contents)
		turnNum := len(req.Contents)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		resp, _ := json.Marshal(map[string]any{
			"candidates": []any{
				map[string]any{
					"content": map[string]any{
						"parts": []any{map[string]any{"text": "reply-" + string(rune('0'+turnNum))}},
					},
				},
			},
		})
		w.Write(resp)
	})

	agent := mustProcessor(t, stepdef.Action, "langchain4jagent", map[string]any{
		"apiKey":             "gem-key",
		"model":              "gemini-2.5-flash",
		"memoryId":           "${header.UUID}",
		"maxMemoryMessages":  4,
		"tags":               "weather",
		"websearchapikey":    "ws-key",
		"baseUrl":            srv.URL,
		"trustStoreFile":     testTrustStore,
		"trustStorePassword": testPassword,
	}).(stepdef.ActionProcessor)

	// Turn 1 for session-A
	m1 := message.New("first question")
	m1["UUID"] = "session-A"
	out1, err := agent.Process(context.Background(), m1)
	if err != nil || out1[message.Body] != "reply-1" {
		t.Fatalf("turn 1: %v %v", out1, err)
	}

	// Turn 2 for session-A should carry turn 1 user + model turns plus turn 2 user turn (3 contents).
	m2 := message.New("second question")
	m2["UUID"] = "session-A"
	out2, err := agent.Process(context.Background(), m2)
	if err != nil || out2[message.Body] != "reply-3" {
		t.Fatalf("turn 2: %v %v", out2, err)
	}

	// Separate session-B starts fresh (1 content).
	mB := message.New("hello from B")
	mB["UUID"] = "session-B"
	outB, err := agent.Process(context.Background(), mB)
	if err != nil || outB[message.Body] != "reply-1" {
		t.Fatalf("session-B: %v %v", outB, err)
	}

	// Turn 3 for session-A: bounded to maxMemoryMessages=4 prior + 1 new = 5 contents.
	m3 := message.New("third question")
	m3["UUID"] = "session-A"
	out3, err := agent.Process(context.Background(), m3)
	if err != nil || out3[message.Body] != "reply-5" {
		t.Fatalf("turn 3: %v %v", out3, err)
	}
	// Turn 4 for session-A: history was trimmed to last 4 turns, so 4 prior + 1 new = 5 contents.
	m4 := message.New("fourth question")
	m4["UUID"] = "session-A"
	out4, err := agent.Process(context.Background(), m4)
	if err != nil || out4[message.Body] != "reply-5" {
		t.Fatalf("turn 4 (bounded): %v %v", out4, err)
	}
}

func TestAIActionErrorsAndGuard(t *testing.T) {
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"rate_limit_exceeded"}`, http.StatusTooManyRequests)
	})

	// Error status code from provider.
	p := mustProcessor(t, stepdef.Action, "openai", map[string]any{
		"apiKey":             "sk-test",
		"model":              "gpt-4o-mini",
		"baseUrl":            srv.URL,
		"trustStoreFile":     testTrustStore,
		"trustStorePassword": testPassword,
	}).(stepdef.ActionProcessor)
	if _, err := p.Process(context.Background(), message.New("hi")); err == nil || !strings.Contains(err.Error(), "429") {
		t.Errorf("429 err = %v", err)
	}

	// Capability guard blocks disallowed AI host.
	ctx := guarded(t, map[string][]string{stepdef.NetConnect: {"api.openai.com:443"}})
	var ce *stepdef.CapabilityError
	if _, err := p.Process(ctx, message.New("hi")); !errors.As(err, &ce) || ce.Kind != stepdef.NetConnect {
		t.Fatalf("guard err = %v, want *stepdef.CapabilityError", err)
	}

	// Missing API key.
	t.Setenv("OPENAI_API_KEY", "")
	pNoKey := mustProcessor(t, stepdef.Action, "openai", map[string]any{"model": "gpt-4o-mini"}).(stepdef.ActionProcessor)
	if _, err := pNoKey.Process(context.Background(), message.New("hi")); err == nil || !strings.Contains(err.Error(), "missing API key") {
		t.Errorf("missing key err = %v", err)
	}

	// Missing model on langchain4jchat.
	pNoModel := mustProcessor(t, stepdef.Action, "langchain4jchat", map[string]any{"apiKey": "k"}).(stepdef.ActionProcessor)
	if _, err := pNoModel.Process(context.Background(), message.New("hi")); err == nil || !strings.Contains(err.Error(), "missing model") {
		t.Errorf("missing model err = %v", err)
	}

	// Invalid options.
	wantInvalid(t, stepdef.Action, "openai", map[string]any{"baseUrl": "ftp://bad"}, "option baseUrl")
	wantInvalid(t, stepdef.Action, "openai", map[string]any{"temperature": -1}, "option temperature")
	wantInvalid(t, stepdef.Action, "langchain4jchat", map[string]any{"unknown": "x"}, "unknown option")
	wantInvalid(t, stepdef.Action, "langchain4jagent", map[string]any{"maxMemoryMessages": 0}, "option maxMemoryMessages")
	wantInvalid(t, stepdef.Action, "springaichat", map[string]any{"timeout": 0}, "option timeout")
}
