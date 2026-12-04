package impl

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	flowdef "dif/flows/definition"
	"dif/keystore"
	"dif/message"
	stepdef "dif/steps/definition"
)

// httpsSource receives HTTPS requests on host:port/path and replies with the
// outcome of the flow (request-reply). The body of a request is the message
// body and its headers are message headers; the reply is the final body with
// the message's headers (see writeMessageHeaders), its Content-Type and its
// identity headers. A one-way (InOnly) source replies at once with the
// request instead. A flow that fails is answered with 500 and the id of the
// message, its error's text only with exposeErrors; a service contract's
// input errors (400) and faults keep their detail.
//
// The headers of the request (and its query parameters) are also recorded as
// the message's inbound headers (message.Inbound), which a flow with scoped
// headers does not send on.
type httpsSource struct {
	addr, path          string
	matchPrefix         bool
	oneWay              bool
	preserveHTTPHeaders bool
	exposeErrors        bool   // answer an unhandled failure with its text instead of a generic one
	method              string // the only HTTP method served; "" for any
	produces            string // Content-Type of a reply that sets none; "" for text
	identity            string // absolute path of the keystore
	cert                tls.Certificate
	basicAuth           bool
	authUsername        string
	authPassword        string
	clientRoots         *x509.CertPool
	listeners           *httpsListeners // of the runtime: sources on one address share its listener
}

func newHTTPSSource(_ string, p stepdef.Params) (stepdef.Processor, error) {
	addr, path, err := splitAddress(p["path"].(string))
	if err != nil {
		return nil, err
	}
	abs, cert, err := loadServerIdentity(p)
	if err != nil {
		return nil, err
	}
	authUser, _ := p["authUsername"].(string)
	authPass, _ := p["authPassword"].(string)
	if authPass != "" && authUser == "" {
		return nil, fmt.Errorf("option authUsername: required when authPassword is set")
	}
	var clientRoots *x509.CertPool
	if trustSrc := strings.TrimSpace(optString(p, "clientTrustStore")); trustSrc != "" {
		trustPass, _ := p["clientTrustStorePassword"].(string)
		clientRoots, err = loadTrustPoolSource(trustSrc, trustPass)
		if err != nil {
			return nil, fmt.Errorf("client trust store: %w", err)
		}
	}
	rt, err := channelRuntime(p)
	if err != nil {
		return nil, err
	}
	return httpsSource{
		addr:                addr,
		path:                path,
		matchPrefix:         p["matchPrefix"].(bool) || p["matchOnUriPrefix"].(bool),
		oneWay:              p["exchangePattern"] == message.InOnly,
		preserveHTTPHeaders: p["preserveHttpHeaders"].(bool),
		exposeErrors:        p["exposeErrors"].(bool),
		identity:            abs,
		cert:                cert,
		basicAuth:           authUser != "",
		authUsername:        authUser,
		authPassword:        authPass,
		clientRoots:         clientRoots,
		listeners:           rt.https,
	}, nil
}

// loadServerIdentity loads the keystore of the options serverIdentityFile and
// serverIdentityPassword, and returns its absolute path and certificate.
func loadServerIdentity(p stepdef.Params) (string, tls.Certificate, error) {
	file := p["serverIdentityFile"].(string)
	pw, given, err := serverIdentityPassword.get(p)
	if err != nil {
		return "", tls.Certificate{}, err
	}
	cert, err := keystore.LoadIdentity(file, pw)
	if err != nil {
		return "", cert, serverIdentityPassword.explain("server identity", err, given)
	}
	abs, err := filepath.Abs(file)
	return abs, cert, err
}

// Run serves the path until ctx is done. It fails when the address cannot be
// bound or the path is already served by another flow.
func (s httpsSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}

func (s httpsSource) RunReady(ctx context.Context, emit stepdef.Emit, ready func()) error {
	if err := stepdef.Permit(ctx, stepdef.NetListen, listenTarget(s.addr)); err != nil {
		return err
	}
	unregister, server, err := s.listeners.serve(s.addr, s.identity, s.cert, s.path, s.matchPrefix, s.clientRoots != nil, s.handler(emit))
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

func (s httpsSource) handler(emit stepdef.Emit) http.HandlerFunc {
	type outcome struct {
		m   message.Message
		err error
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if s.clientRoots != nil {
			if err := s.verifyClientCert(r.TLS); err != nil {
				if errors.Is(err, errNoClientCert) {
					http.Error(w, "client certificate required", http.StatusUnauthorized)
				} else {
					http.Error(w, "untrusted client certificate", http.StatusForbidden)
				}
				return
			}
		}
		if s.basicAuth {
			user, pass, ok := r.BasicAuth()
			userMatch := subtle.ConstantTimeCompare([]byte(user), []byte(s.authUsername)) == 1
			passMatch := subtle.ConstantTimeCompare([]byte(pass), []byte(s.authPassword)) == 1
			if !ok || !userMatch || !passMatch {
				w.Header().Set("WWW-Authenticate", `Basic realm="dif"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		if s.method != "" && r.Method != s.method {
			w.Header().Set("Allow", s.method)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodySize))
		if err != nil {
			http.Error(w, "cannot read request: "+err.Error(), http.StatusBadRequest)
			return
		}

		// Header names arrive canonicalized ("Content-Type"), so they never
		// clash with the body or metadata keys.
		m := message.Message{message.Body: string(body)}
		for k, v := range r.Header {
			m[k] = strings.Join(v, ",")
		}
		addQueryHeaders(m, r.URL.Query())
		m[message.Timestamp] = time.Now().Format(time.RFC3339Nano)
		if id := r.Header.Get(traceIDHeader); id != "" {
			m[message.TraceID] = id
		}
		delete(m, http.CanonicalHeaderKey(traceIDHeader))
		m.RecordInbound() // the request's headers and query parameters, before identity and http.*
		m.EnsureIdentity()
		m[message.WireHeaders] = true
		if s.preserveHTTPHeaders {
			m["http.method"] = r.Method
			m["http.path"] = r.URL.Path
			m["http.query"] = r.URL.RawQuery
			m["http.uri"] = r.URL.RequestURI()
		}

		if s.oneWay {
			reply := m.Copy()
			delete(reply, message.WireHeaders)
			if emit(m, nil) != nil {
				http.Error(w, "flow is not running", http.StatusServiceUnavailable)
				return
			}
			writeReply(w, reply, s.produces)
			return
		}

		id, _ := m[message.MessageID].(string) // the flow may change the message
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
				// An unhandled failure is in the flow's log and its error
				// registry; its text may tell the caller about the inside
				// (addresses, paths, queries), so the caller gets the id
				// of the message to quote, unless exposeErrors.
				if s.exposeErrors {
					http.Error(w, o.err.Error(), http.StatusInternalServerError)
				} else {
					http.Error(w, internalError(id), http.StatusInternalServerError)
				}
				return
			}
			writeReply(w, o.m, s.produces)
		case <-r.Context().Done(): // the client went away
		}
	}
}

// internalError is the body of the reply to a request whose flow failed,
// without the error's text: the id of the message, to quote.
func internalError(messageID string) string {
	if messageID == "" || !validHeader("Message-Id", messageID) {
		return "internal error"
	}
	return "internal error (Message-Id " + messageID + ")"
}

// addQueryHeaders adds the query parameters as headers, as Camel's HTTP
// consumers do: ?config=A sets the header config. A parameter with several
// values becomes one comma-separated header. A request header of the same name
// stays, and the body and metadata are not reachable from outside.
func addQueryHeaders(m message.Message, query url.Values) {
	for k, v := range query {
		if _, set := m[k]; set || k == message.Body || strings.HasPrefix(k, message.MetadataPrefix) {
			continue
		}
		m[k] = strings.Join(v, ",")
	}
}

// notReturned are the message headers a reply never carries, besides those
// notForwarded names: the credentials of the request, which a flow that keeps
// the request's headers would otherwise send back (and into every log on the
// way), and the date, which the server writes itself.
var notReturned = map[string]bool{"Authorization": true, "Cookie": true, "Date": true}

// writeMessageHeaders adds the headers of m to h, as Camel's HTTP consumers
// return the headers of the message. Not returned are the body, metadata,
// the http.* and error.* headers (internal to DIF), the headers of one HTTP
// hop and the credentials (see notForwarded and notReturned), Content-Type
// (writeReply decides it), and anything whose name is no valid HTTP header
// name or whose value has no text form (maps, slices and bytes). Line breaks
// in a value become spaces, as servlet containers such as Jetty write them,
// so a value can never start another header.
func writeMessageHeaders(h http.Header, m message.Message) {
	for k, v := range m {
		name := http.CanonicalHeaderKey(k)
		if k == message.Body || message.IsMetadata(k) || strings.HasPrefix(k, "http.") || strings.HasPrefix(k, "error.") ||
			name == "Content-Type" || notForwarded[name] || notReturned[name] {
			continue
		}
		if s, ok := headerText(v); ok && validHeader(k, "") {
			h.Set(k, singleLine(s))
		}
	}
}

// singleLine replaces the control characters of a header value, such as line
// breaks, by spaces.
func singleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' && r != '\t' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// headerText renders a header value that has a plain text form.
func headerText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case bool, int, int64, float64, json.Number:
		return fmt.Sprint(x), true
	}
	return "", false
}

// writeReply writes the body of m with its headers (see writeMessageHeaders),
// its Content-Type, else produces, else text.
func writeReply(w http.ResponseWriter, m message.Message, produces string) {
	writeReplyStatus(w, http.StatusOK, m, produces)
}

func writeReplyStatus(w http.ResponseWriter, status int, m message.Message, produces string) {
	writeMessageHeaders(w.Header(), m)
	writeIdentityHeaders(w.Header(), m)
	ct, _ := m[message.ContentType].(string)
	if ct == "" {
		ct = produces
	}
	if ct == "" {
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	w.Write(bytesOf(m[message.Body]))
}

// splitAddress splits the path of an https URI, //host[:port]/path, into the
// address to listen on (port 443 by default) and the path.
func splitAddress(uriPath string) (addr, path string, err error) {
	rest, ok := strings.CutPrefix(uriPath, "//")
	host, path, _ := strings.Cut(rest, "/")
	if !ok || host == "" {
		return "", "", fmt.Errorf("uri: want https://host:port/path")
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "443")
	}
	return host, "/" + path, nil
}

// keystorePassword is where a step gets a keystore password: the option, or
// else the environment variable.
type keystorePassword struct{ option, env string }

var (
	serverIdentityPassword = keystorePassword{"serverIdentityPassword", "DIF_SERVER_IDENTITY_PASSWORD"}
	trustStorePassword     = keystorePassword{"trustStorePassword", "DIF_TRUSTSTORE_PASSWORD"}
)

// get returns the password; given reports whether one was set at all (a
// keystore may have an empty password).
func (k keystorePassword) get(p stepdef.Params) (pw string, given bool, err error) {
	if pw, ok := p[k.option].(string); ok {
		return pw, true, nil
	}
	return environmentSecret(k.env)
}

// explain wraps a keystore error; when no password was given and the
// keystore needs one, it says how to give it.
func (k keystorePassword) explain(what string, err error, given bool) error {
	if !given && errors.Is(err, keystore.ErrWrongPassword) {
		return fmt.Errorf("%s: %w; no password was given: set the %s option or the %s environment variable", what, err, k.option, k.env)
	}
	return fmt.Errorf("%s: %w", what, err)
}

var errNoClientCert = errors.New("no client certificate presented")

func (s httpsSource) verifyClientCert(state *tls.ConnectionState) error {
	if state == nil || len(state.PeerCertificates) == 0 {
		return errNoClientCert
	}
	opts := x509.VerifyOptions{
		Roots:     s.clientRoots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if len(state.PeerCertificates) > 1 {
		opts.Intermediates = x509.NewCertPool()
		for _, ic := range state.PeerCertificates[1:] {
			opts.Intermediates.AddCert(ic)
		}
	}
	_, err := state.PeerCertificates[0].Verify(opts)
	return err
}

// decodePKCS12DataURI decodes a data:application/x-pkcs12;base64,... URI.
// isData is false when src is not a data URI (so it should be read as a file).
func decodePKCS12DataURI(src string) (data []byte, isData bool, err error) {
	if !strings.HasPrefix(src, "data:") {
		return nil, false, nil
	}
	meta, payload, found := strings.Cut(src, ",")
	if !found {
		return nil, true, fmt.Errorf("invalid data URI: missing comma")
	}
	if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(meta)), ";base64") {
		return nil, true, fmt.Errorf("invalid data URI: expected base64 encoding")
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, payload)
	raw, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return nil, true, fmt.Errorf("invalid base64 in data URI: %w", err)
	}
	return raw, true, nil
}

// loadIdentitySource loads a PKCS#12 identity from either a data:... URI or a file path.
func loadIdentitySource(src, pw string) (tls.Certificate, error) {
	if raw, isData, err := decodePKCS12DataURI(src); isData {
		if err != nil {
			return tls.Certificate{}, err
		}
		return keystore.DecodeIdentity(raw, pw)
	}
	return keystore.LoadIdentity(src, pw)
}

// loadTrustPoolSource loads a PKCS#12 trust pool from either a data:... URI or a file path.
func loadTrustPoolSource(src, pw string) (*x509.CertPool, error) {
	if raw, isData, err := decodePKCS12DataURI(src); isData {
		if err != nil {
			return nil, err
		}
		return keystore.DecodeTrustPool(raw, pw)
	}
	return keystore.LoadTrustPool(src, pw)
}
