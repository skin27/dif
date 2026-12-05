package impl

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"

	"gopkg.in/yaml.v3"
)

// openAPIDoc is the subset of OpenAPI 3.x (and Swagger 2.0) parsed by the
// restopenapi source and action.
type openAPIDoc struct {
	OpenAPI string `json:"openapi" yaml:"openapi"`
	Swagger string `json:"swagger" yaml:"swagger"`
	Servers []struct {
		URL string `json:"url" yaml:"url"`
	} `json:"servers" yaml:"servers"`
	Host     string                     `json:"host" yaml:"host"`
	BasePath string                     `json:"basePath" yaml:"basePath"`
	Schemes  []string                   `json:"schemes" yaml:"schemes"`
	Paths    map[string]openAPIPathItem `json:"paths" yaml:"paths"`
}

type openAPIPathItem struct {
	Get     *openAPIOp `json:"get" yaml:"get"`
	Post    *openAPIOp `json:"post" yaml:"post"`
	Put     *openAPIOp `json:"put" yaml:"put"`
	Delete  *openAPIOp `json:"delete" yaml:"delete"`
	Patch   *openAPIOp `json:"patch" yaml:"patch"`
	Head    *openAPIOp `json:"head" yaml:"head"`
	Options *openAPIOp `json:"options" yaml:"options"`
	Trace   *openAPIOp `json:"trace" yaml:"trace"`
}

type openAPIOp struct {
	OperationID string `json:"operationId" yaml:"operationId"`
	Summary     string `json:"summary" yaml:"summary"`
}

type openAPIRoute struct {
	method      string
	path        string // full path template including basePath, e.g. /v1/items/{id}
	rawPath     string // path template from paths map, e.g. /items/{id}
	operationID string
	segments    []openAPISegment
	literals    int
}

type openAPISegment struct {
	literal string
	param   string // non-empty when segment is {param}
}

type parsedOpenAPI struct {
	empty     bool
	serverURL string
	basePath  string
	routes    []openAPIRoute
}

func loadOpenAPISpec(p stepdef.Params) (*parsedOpenAPI, error) {
	raw := optString(p, "resource")
	if strings.TrimSpace(raw) == "" {
		if file := strings.TrimSpace(optString(p, "specFile")); file != "" {
			data, err := os.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("option specFile: %w", err)
			}
			raw = string(data)
		}
	}
	return parseOpenAPISpec(raw)
}

func parseOpenAPISpec(raw string) (*parsedOpenAPI, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return &parsedOpenAPI{empty: true}, nil
	}
	var doc openAPIDoc
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
			return nil, fmt.Errorf("invalid OpenAPI JSON: %w", err)
		}
	} else {
		if err := yaml.Unmarshal([]byte(trimmed), &doc); err != nil {
			return nil, fmt.Errorf("invalid OpenAPI YAML: %w", err)
		}
	}
	if strings.TrimSpace(doc.OpenAPI) == "" && strings.TrimSpace(doc.Swagger) == "" {
		return nil, fmt.Errorf("invalid OpenAPI specification: missing openapi or swagger version")
	}

	serverURL, basePath := extractOpenAPIServer(doc)
	paths := make([]string, 0, len(doc.Paths))
	for k := range doc.Paths {
		paths = append(paths, k)
	}
	sort.Strings(paths)

	var routes []openAPIRoute
	for _, pth := range paths {
		item := doc.Paths[pth]
		methods := []struct {
			name string
			op   *openAPIOp
		}{
			{http.MethodGet, item.Get},
			{http.MethodPost, item.Post},
			{http.MethodPut, item.Put},
			{http.MethodDelete, item.Delete},
			{http.MethodPatch, item.Patch},
			{http.MethodHead, item.Head},
			{http.MethodOptions, item.Options},
			{http.MethodTrace, item.Trace},
		}
		fullPath := joinOpenAPIPath(basePath, pth)
		segs, lits := parsePathTemplate(fullPath)
		for _, m := range methods {
			if m.op == nil {
				continue
			}
			routes = append(routes, openAPIRoute{
				method:      m.name,
				path:        fullPath,
				rawPath:     pth,
				operationID: strings.TrimSpace(m.op.OperationID),
				segments:    segs,
				literals:    lits,
			})
		}
	}
	return &parsedOpenAPI{
		serverURL: serverURL,
		basePath:  basePath,
		routes:    routes,
	}, nil
}

func extractOpenAPIServer(doc openAPIDoc) (serverURL, basePath string) {
	if len(doc.Servers) > 0 {
		raw := strings.TrimSpace(doc.Servers[0].URL)
		if raw != "" {
			if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
				return strings.TrimRight(u.String(), "/"), strings.TrimRight(u.Path, "/")
			}
			if strings.HasPrefix(raw, "/") {
				return "", strings.TrimRight(raw, "/")
			}
		}
	}
	if strings.TrimSpace(doc.Host) != "" {
		scheme := "https"
		if len(doc.Schemes) > 0 && strings.TrimSpace(doc.Schemes[0]) != "" {
			scheme = strings.TrimSpace(doc.Schemes[0])
		}
		bp := strings.TrimRight(strings.TrimSpace(doc.BasePath), "/")
		return scheme + "://" + strings.TrimSpace(doc.Host) + bp, bp
	}
	return "", strings.TrimRight(strings.TrimSpace(doc.BasePath), "/")
}

func joinOpenAPIPath(base, p string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	s := "/" + strings.TrimLeft(strings.TrimSpace(p), "/")
	if b == "" || b == "/" {
		return s
	}
	if s == "/" {
		return b
	}
	return b + s
}

func parsePathTemplate(tmpl string) ([]openAPISegment, int) {
	clean := strings.Trim(tmpl, "/")
	if clean == "" {
		return nil, 0
	}
	parts := strings.Split(clean, "/")
	segs := make([]openAPISegment, len(parts))
	lits := 0
	for i, part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") && len(part) > 2 {
			segs[i] = openAPISegment{param: part[1 : len(part)-1]}
		} else {
			segs[i] = openAPISegment{literal: part}
			lits++
		}
	}
	return segs, lits
}

func (r openAPIRoute) matchPath(reqPath string) (map[string]string, bool) {
	clean := strings.Trim(reqPath, "/")
	var parts []string
	if clean != "" {
		parts = strings.Split(clean, "/")
	}
	if len(parts) != len(r.segments) {
		return nil, false
	}
	var params map[string]string
	for i, seg := range r.segments {
		if seg.param != "" {
			if params == nil {
				params = map[string]string{}
			}
			val, err := url.PathUnescape(parts[i])
			if err != nil {
				val = parts[i]
			}
			params[seg.param] = val
		} else if parts[i] != seg.literal {
			return nil, false
		}
	}
	return params, true
}

func commonMountPath(routes []openAPIRoute) string {
	if len(routes) == 0 {
		return "/"
	}
	var prefix []string
	for _, seg := range routes[0].segments {
		if seg.param != "" {
			break
		}
		prefix = append(prefix, seg.literal)
	}
	for _, rt := range routes[1:] {
		n := 0
		for n < len(prefix) && n < len(rt.segments) && rt.segments[n].param == "" && rt.segments[n].literal == prefix[n] {
			n++
		}
		prefix = prefix[:n]
	}
	if len(prefix) == 0 {
		return "/"
	}
	return "/" + strings.Join(prefix, "/")
}

// restOpenAPISource serves the HTTP endpoints defined in an OpenAPI 3.x
// specification on the shared HTTPS listener.
type restOpenAPISource struct {
	empty        bool
	addr         string
	mountPath    string
	routes       []openAPIRoute
	oneWay       bool
	exposeErrors bool
	identity     string
	cert         tls.Certificate
	listeners    *httpsListeners // of the runtime: sources on one address share its listener
}

func newRestOpenAPISource(_ string, p stepdef.Params) (stepdef.Processor, error) {
	spec, err := loadOpenAPISpec(p)
	if err != nil {
		return nil, err
	}
	if spec.empty {
		return restOpenAPISource{
			empty:        true,
			addr:         p["address"].(string),
			oneWay:       p["exchangePattern"] == message.InOnly,
			exposeErrors: p["exposeErrors"].(bool),
		}, nil
	}
	abs, cert, err := loadServerIdentity(p)
	if err != nil {
		return nil, err
	}
	mount := strings.TrimSpace(optString(p, "path"))
	if mount != "" {
		mount = "/" + strings.TrimLeft(mount, "/")
	} else {
		mount = commonMountPath(spec.routes)
	}
	rt, err := channelRuntime(p)
	if err != nil {
		return nil, err
	}
	return restOpenAPISource{
		addr:         p["address"].(string),
		mountPath:    mount,
		routes:       spec.routes,
		oneWay:       p["exchangePattern"] == message.InOnly,
		exposeErrors: p["exposeErrors"].(bool),
		identity:     abs,
		cert:         cert,
		listeners:    rt.https,
	}, nil
}

func (s restOpenAPISource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}

func (s restOpenAPISource) RunReady(ctx context.Context, emit stepdef.Emit, ready func()) error {
	if s.empty {
		ready()
		<-ctx.Done()
		return nil
	}
	if err := stepdef.Permit(ctx, stepdef.NetListen, listenTarget(s.addr)); err != nil {
		return err
	}
	unregister, server, err := s.listeners.serve(s.addr, s.identity, s.cert, s.mountPath, true, false, s.handler(emit))
	if err != nil {
		return err
	}
	defer func() {
		shutdown := stepdef.ShutdownContext(ctx)
		if shutdown == nil {
			var cancel context.CancelFunc
			shutdown, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		unregister(shutdown)
	}()
	ready()
	select {
	case <-ctx.Done():
		return nil
	case <-server.done:
		if ctx.Err() != nil {
			return nil
		}
		err := fmt.Errorf("HTTPS listener stopped: %w", server.err)
		stepdef.ReportSourceFailure(ctx, err)
		return err
	}
}

func (s restOpenAPISource) matchRoute(method, reqPath string) (matched *openAPIRoute, params map[string]string, allowed []string) {
	bestLiterals := -1
	for i := range s.routes {
		rt := &s.routes[i]
		p, ok := rt.matchPath(reqPath)
		if !ok {
			continue
		}
		if !slices.Contains(allowed, rt.method) {
			allowed = append(allowed, rt.method)
		}
		if rt.method == method && rt.literals > bestLiterals {
			matched = rt
			params = p
			bestLiterals = rt.literals
		}
	}
	sort.Strings(allowed)
	return matched, params, allowed
}

func (s restOpenAPISource) handler(emit stepdef.Emit) http.HandlerFunc {
	type outcome struct {
		m   message.Message
		err error
	}
	return func(w http.ResponseWriter, r *http.Request) {
		matched, params, allowed := s.matchRoute(r.Method, r.URL.Path)
		if matched == nil {
			if len(allowed) > 0 {
				w.Header().Set("Allow", strings.Join(allowed, ", "))
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			http.NotFound(w, r)
			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodySize))
		if err != nil {
			http.Error(w, "cannot read request: "+err.Error(), http.StatusBadRequest)
			return
		}

		m := message.Message{message.Body: string(body)}
		for k, v := range r.Header {
			m[k] = strings.Join(v, ",")
		}
		addQueryHeaders(m, r.URL.Query())
		for k, v := range params {
			if k != message.Body && !strings.HasPrefix(k, message.MetadataPrefix) {
				m[k] = v
			}
		}
		m[message.Timestamp] = time.Now().Format(time.RFC3339Nano)
		if id := r.Header.Get(traceIDHeader); id != "" {
			m[message.TraceID] = id
		}
		delete(m, http.CanonicalHeaderKey(traceIDHeader))
		m.RecordInbound()
		m.EnsureIdentity()
		m[message.WireHeaders] = true
		m["http.method"] = r.Method
		m["http.path"] = r.URL.Path
		m["http.query"] = r.URL.RawQuery
		m["http.uri"] = r.URL.RequestURI()
		if matched.operationID != "" {
			m["openapi.operationId"] = matched.operationID
		}

		if s.oneWay {
			reply := m.Copy()
			delete(reply, message.WireHeaders)
			if emit(m, nil) != nil {
				http.Error(w, "flow is not running", http.StatusServiceUnavailable)
				return
			}
			writeReply(w, reply, "")
			return
		}

		id, _ := m[message.MessageID].(string)
		done := make(chan outcome, 1)
		if emit(m, func(out message.Message, err error) { done <- outcome{out, err} }) != nil {
			http.Error(w, "flow is not running", http.StatusServiceUnavailable)
			return
		}
		select {
		case o := <-done:
			if o.err != nil {
				var ce *flowdef.ContractError
				if errors.As(o.err, &ce) && ce.Kind == "input" {
					http.Error(w, o.err.Error(), http.StatusBadRequest)
					return
				}
				var fe *flowdef.FaultError
				if errors.As(o.err, &fe) && fe.Contracted && fe.Message != nil {
					writeReplyStatus(w, http.StatusInternalServerError, fe.Message, "")
					return
				}
				if s.exposeErrors {
					http.Error(w, o.err.Error(), http.StatusInternalServerError)
				} else {
					http.Error(w, internalError(id), http.StatusInternalServerError)
				}
				return
			}
			writeReply(w, o.m, "")
		case <-r.Context().Done():
		}
	}
}

// restOpenAPIAction invokes an operation defined in an OpenAPI 3.x
// specification over HTTP/HTTPS, substituting {param} path templates from
// message headers.
type restOpenAPIAction struct {
	empty          bool
	baseURL        string
	method         string
	pathTemplate   string
	operationID    string
	client         *http.Client
	scope          headerScope
	throwOnFailure bool
	cookies        *cookieStore // of the runtime
}

var openAPIParamRe = regexp.MustCompile(`\{([^{}]+)\}`)

func newRestOpenAPIAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	spec, err := loadOpenAPISpec(p)
	if err != nil {
		return nil, err
	}
	if spec.empty {
		return restOpenAPIAction{empty: true}, nil
	}
	if len(spec.routes) == 0 {
		return nil, fmt.Errorf("OpenAPI specification defines no operations")
	}

	opID := strings.TrimSpace(optString(p, "operationId"))
	if opID == "" {
		opID = strings.TrimSpace(optString(p, "path"))
	}
	var target *openAPIRoute
	if opID != "" {
		for i := range spec.routes {
			if spec.routes[i].operationID == opID {
				target = &spec.routes[i]
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("option operationId: operation %q not found in OpenAPI specification", opID)
		}
	} else {
		target = &spec.routes[0]
	}

	baseURL := strings.TrimSpace(optString(p, "host"))
	pathTmpl := target.rawPath
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("option host: want http(s)://host[:port], got %q", baseURL)
		}
		baseURL = strings.TrimRight(u.String(), "/")
		// If host has no path but spec has a basePath, include basePath.
		if u.Path == "" || u.Path == "/" {
			pathTmpl = target.path
		}
	} else if spec.serverURL != "" {
		baseURL = strings.TrimRight(spec.serverURL, "/")
		pathTmpl = target.rawPath
	} else {
		return nil, fmt.Errorf("OpenAPI specification has no server URL and option host is not set")
	}

	client, err := httpsClient(p)
	if err != nil {
		return nil, err
	}
	scope, err := newHeaderScope(p)
	if err != nil {
		return nil, err
	}
	rt, err := channelRuntime(p)
	if err != nil {
		return nil, err
	}
	return restOpenAPIAction{
		baseURL:        baseURL,
		method:         target.method,
		pathTemplate:   pathTmpl,
		operationID:    target.operationID,
		client:         client,
		scope:          scope,
		throwOnFailure: p["throwExceptionOnFailure"].(bool),
		cookies:        rt.cookies,
	}, nil
}

// Stop closes the idle connections of the step's client, when its flow stops.
func (a restOpenAPIAction) Stop(context.Context) error { return closeIdle(a.client) }

func (a restOpenAPIAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	if a.empty {
		return nil, fmt.Errorf("restopenapi: OpenAPI specification is empty")
	}
	m.EnsureIdentity()

	var missingParam string
	resolvedPath := openAPIParamRe.ReplaceAllStringFunc(a.pathTemplate, func(match string) string {
		name := match[1 : len(match)-1]
		if v, ok := lookupMessageHeader(m, name); ok {
			return url.PathEscape(v)
		}
		if missingParam == "" {
			missingParam = name
		}
		return match
	})
	if missingParam != "" {
		return nil, fmt.Errorf("restopenapi: missing path parameter %q in message headers", missingParam)
	}

	targetURL := a.baseURL + "/" + strings.TrimLeft(resolvedPath, "/")
	var body io.Reader
	switch a.method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
	default:
		body = bytes.NewReader(bytesOf(m[message.Body]))
	}

	req, err := http.NewRequestWithContext(ctx, a.method, targetURL, body)
	if err != nil {
		return nil, err
	}
	for k, v := range m {
		s, ok := v.(string)
		if !ok || k == message.Body || message.IsMetadata(k) || strings.HasPrefix(k, "http.") || strings.EqualFold(k, traceIDHeader) ||
			notForwarded[http.CanonicalHeaderKey(k)] || !validHeader(k, s) || a.scope.withholds(m, k, s) {
			continue
		}
		req.Header.Set(k, s)
	}
	writeIdentityHeaders(req.Header, m)
	a.cookies.addTo(req)

	resp, err := a.client.Do(req)
	if timedOut(ctx, err) {
		return nil, fmt.Errorf("%s %s: %w", a.method, targetURL, clientTimeout(ctx, err, a.client, "socketTimeout", false))
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	a.cookies.keep(req.URL, resp.Cookies())

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
	if timedOut(ctx, err) {
		return nil, fmt.Errorf("%s %s: %w", a.method, targetURL, clientTimeout(ctx, err, a.client, "socketTimeout", true))
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: reading response: %w", a.method, targetURL, err)
	}
	if a.throwOnFailure && resp.StatusCode >= 400 {
		return nil, fmt.Errorf("%s %s: %s", a.method, targetURL, resp.Status)
	}

	m[message.Body] = string(data)
	m["http.status"] = resp.StatusCode
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		m[message.ContentType] = ct
	} else {
		delete(m, message.ContentType)
	}
	return m, nil
}

func lookupMessageHeader(m message.Message, name string) (string, bool) {
	if v, ok := m[name]; ok {
		if s, ok := headerText(v); ok {
			return s, true
		}
	}
	for k, v := range m {
		if k != message.Body && !message.IsMetadata(k) && strings.EqualFold(k, name) {
			if s, ok := headerText(v); ok {
				return s, true
			}
		}
	}
	return "", false
}
