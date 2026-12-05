package impl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"dif/message"
	stepdef "dif/steps/definition"
)

const (
	defaultOpenAIBaseURL = "https://api.openai.com"
	defaultGeminiBaseURL = "https://generativelanguage.googleapis.com"
	maxAIMemoryKeys      = 1024
)

type aiTurn struct {
	role string // "user" or "assistant"
	text string
}

// aiMemory stores bounded per-memoryId conversation histories safely across
// concurrent messages.
type aiMemory struct {
	mu      sync.Mutex
	maxMsgs int
	order   []string
	history map[string][]aiTurn
}

func newAIMemory(maxMsgs int) *aiMemory {
	if maxMsgs < 1 {
		maxMsgs = 20
	}
	return &aiMemory{
		maxMsgs: maxMsgs,
		history: map[string][]aiTurn{},
	}
}

func (mem *aiMemory) snapshot(key string) []aiTurn {
	mem.mu.Lock()
	defer mem.mu.Unlock()
	src := mem.history[key]
	if len(src) == 0 {
		return nil
	}
	out := make([]aiTurn, len(src))
	copy(out, src)
	return out
}

func (mem *aiMemory) append(key string, turns ...aiTurn) {
	mem.mu.Lock()
	defer mem.mu.Unlock()
	if _, exists := mem.history[key]; !exists {
		if len(mem.order) >= maxAIMemoryKeys {
			evict := mem.order[0]
			mem.order = mem.order[1:]
			delete(mem.history, evict)
		}
		mem.order = append(mem.order, key)
	}
	cur := append(mem.history[key], turns...)
	if len(cur) > mem.maxMsgs {
		cur = cur[len(cur)-mem.maxMsgs:]
	}
	mem.history[key] = cur
}

// aiChatAction implements the openai, langchain4jchat, langchain4jagent, and
// springaichat actions using direct stdlib HTTPS calls to OpenAI Chat
// Completions or Google Gemini GenerateContent endpoints.
type aiChatAction struct {
	stepName      string
	model         string
	apiKey        string
	baseURL       string
	systemMessage string
	dynamicSystem *expression
	memoryID      string
	dynamicMemID  *expression
	hasTemp       bool
	temperature   float64
	memory        *aiMemory
	client        *http.Client
}

func newAIAction(stepName string) func(string, stepdef.Params) (stepdef.Processor, error) {
	return func(_ string, p stepdef.Params) (stepdef.Processor, error) {
		baseURL := strings.TrimSpace(optString(p, "baseUrl"))
		if baseURL != "" {
			u, err := url.Parse(baseURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return nil, fmt.Errorf("option baseUrl: want http(s)://host[:port], got %q", baseURL)
			}
			baseURL = strings.TrimRight(u.String(), "/")
		}

		timeoutSec := p["timeout"].(int)
		clientParams := stepdef.Params{
			"trustStoreFile": optString(p, "trustStoreFile"),
			"socketTimeout":  timeoutSec * 1000,
		}
		if pw, ok := p["trustStorePassword"].(string); ok {
			clientParams["trustStorePassword"] = pw
		}
		client, err := httpsClient(clientParams)
		if err != nil {
			return nil, err
		}

		a := &aiChatAction{
			stepName:      stepName,
			model:         strings.TrimSpace(optString(p, "model")),
			apiKey:        optString(p, "apiKey"),
			baseURL:       baseURL,
			systemMessage: optString(p, "systemMessage"),
			memoryID:      optString(p, "memoryId"),
			client:        client,
		}
		if temp, ok := p["temperature"].(float64); ok {
			a.hasTemp = true
			a.temperature = temp
		}
		if strings.Contains(a.systemMessage, "${") {
			x, err := compileExpressionIn(flowOf(p), "simple", a.systemMessage)
			if err != nil {
				return nil, fmt.Errorf("option systemMessage: %w", err)
			}
			a.dynamicSystem = &x
		}
		if strings.Contains(a.memoryID, "${") {
			x, err := compileExpressionIn(flowOf(p), "simple", a.memoryID)
			if err != nil {
				return nil, fmt.Errorf("option memoryId: %w", err)
			}
			a.dynamicMemID = &x
		}
		if stepName == "langchain4jagent" {
			maxMsgs := 20
			if n, ok := p["maxMemoryMessages"].(int); ok && n > 0 {
				maxMsgs = n
			}
			a.memory = newAIMemory(maxMsgs)
		}
		return a, nil
	}
}

func (a *aiChatAction) isGemini() bool {
	return a.stepName != "openai" && strings.HasPrefix(strings.ToLower(a.model), "gemini")
}

func (a *aiChatAction) resolveAPIKey() (string, error) {
	if a.apiKey != "" {
		return a.apiKey, nil
	}
	envName := "OPENAI_API_KEY"
	if a.isGemini() {
		envName = "GEMINI_API_KEY"
	}
	v, _, err := environmentSecret(envName)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("missing API key: set apiKey or environment variable %s", envName)
	}
	return strings.TrimSpace(v), nil
}

// Stop closes the idle connections of the step's client, when its flow stops.
func (a *aiChatAction) Stop(context.Context) error { return closeIdle(a.client) }

func (a *aiChatAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	if a.model == "" {
		return nil, fmt.Errorf("missing model: set option model (or bind a chatModel/agent connection)")
	}
	apiKey, err := a.resolveAPIKey()
	if err != nil {
		return nil, err
	}

	sysMsg := a.systemMessage
	if a.dynamicSystem != nil {
		sysMsg, err = a.dynamicSystem.eval(m, ctx)
		if err != nil {
			return nil, fmt.Errorf("systemMessage: %w", err)
		}
	}

	memKey := ""
	if a.memory != nil && a.memoryID != "" {
		memKey = a.memoryID
		if a.dynamicMemID != nil {
			memKey, err = a.dynamicMemID.eval(m, ctx)
			if err != nil {
				return nil, fmt.Errorf("memoryId: %w", err)
			}
		}
		memKey = strings.TrimSpace(memKey)
	}

	prompt := string(bytesOf(m[message.Body]))
	var history []aiTurn
	if a.memory != nil && memKey != "" {
		history = a.memory.snapshot(memKey)
	}
	turns := append(history, aiTurn{role: "user", text: prompt})

	var reply string
	if a.isGemini() {
		reply, err = a.callGemini(ctx, apiKey, sysMsg, turns)
	} else {
		reply, err = a.callOpenAI(ctx, apiKey, sysMsg, turns)
	}
	if err != nil {
		return nil, err
	}

	if a.memory != nil && memKey != "" {
		a.memory.append(memKey, aiTurn{role: "user", text: prompt}, aiTurn{role: "assistant", text: reply})
	}

	m[message.Body] = reply
	return m, nil
}

func (a *aiChatAction) callOpenAI(ctx context.Context, apiKey, sysMsg string, turns []aiTurn) (string, error) {
	type oaMsg struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	type oaReq struct {
		Model       string   `json:"model"`
		Messages    []oaMsg  `json:"messages"`
		Temperature *float64 `json:"temperature,omitempty"`
	}

	msgs := make([]oaMsg, 0, len(turns)+1)
	if sysMsg != "" {
		msgs = append(msgs, oaMsg{Role: "system", Content: sysMsg})
	}
	for _, t := range turns {
		msgs = append(msgs, oaMsg{Role: t.role, Content: t.text})
	}
	payload := oaReq{Model: a.model, Messages: msgs}
	if a.hasTemp {
		temp := a.temperature
		payload.Temperature = &temp
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	base := a.baseURL
	if base == "" {
		base = defaultOpenAIBaseURL
	}
	endpoint := base + "/v1/chat/completions"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := a.client.Do(req)
	if timedOut(ctx, err) {
		return "", fmt.Errorf("OpenAI API: %w", clientTimeout(ctx, err, a.client, "timeout", false))
	}
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
	if timedOut(ctx, err) {
		return "", fmt.Errorf("OpenAI API: %w", clientTimeout(ctx, err, a.client, "timeout", true))
	}
	if err != nil {
		return "", fmt.Errorf("reading OpenAI response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("OpenAI API %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decoding OpenAI response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("OpenAI API returned no choices")
	}
	return parsed.Choices[0].Message.Content, nil
}

func (a *aiChatAction) callGemini(ctx context.Context, apiKey, sysMsg string, turns []aiTurn) (string, error) {
	type gPart struct {
		Text string `json:"text"`
	}
	type gContent struct {
		Role  string  `json:"role,omitempty"`
		Parts []gPart `json:"parts"`
	}
	type gConfig struct {
		Temperature *float64 `json:"temperature,omitempty"`
	}
	type gReq struct {
		Contents          []gContent `json:"contents"`
		SystemInstruction *gContent  `json:"systemInstruction,omitempty"`
		GenerationConfig  *gConfig   `json:"generationConfig,omitempty"`
	}

	contents := make([]gContent, 0, len(turns))
	for _, t := range turns {
		role := t.role
		if role == "assistant" {
			role = "model"
		}
		contents = append(contents, gContent{
			Role:  role,
			Parts: []gPart{{Text: t.text}},
		})
	}
	payload := gReq{Contents: contents}
	if sysMsg != "" {
		payload.SystemInstruction = &gContent{Parts: []gPart{{Text: sysMsg}}}
	}
	if a.hasTemp {
		temp := a.temperature
		payload.GenerationConfig = &gConfig{Temperature: &temp}
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	base := a.baseURL
	if base == "" {
		base = defaultGeminiBaseURL
	}
	endpoint := base + "/v1beta/models/" + url.PathEscape(a.model) + ":generateContent"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)

	resp, err := a.client.Do(req)
	if timedOut(ctx, err) {
		return "", fmt.Errorf("Gemini API: %w", clientTimeout(ctx, err, a.client, "timeout", false))
	}
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
	if timedOut(ctx, err) {
		return "", fmt.Errorf("Gemini API: %w", clientTimeout(ctx, err, a.client, "timeout", true))
	}
	if err != nil {
		return "", fmt.Errorf("reading Gemini response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Gemini API %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decoding Gemini response: %w", err)
	}
	if len(parsed.Candidates) == 0 {
		return "", fmt.Errorf("Gemini API returned no candidates")
	}
	var out strings.Builder
	for _, part := range parsed.Candidates[0].Content.Parts {
		out.WriteString(part.Text)
	}
	return out.String(), nil
}
