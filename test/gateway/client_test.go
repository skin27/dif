package gateway_test

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// This file mirrors GatewayClient.java of the Fluxygen backend
// (app/backend/src/main/java/com/fluxygen/backend/runtime/GatewayClient.java)
// method for method: the same method, path, headers and body, quirks
// included. The comment on each names the Java method. The contract test
// talks to DIF only through it.

// credentials are GatewayCredentials: the e-mail and the password digest of
// a user of the app.
type credentials struct{ email, digest string }

// basicAuthorization is GatewayCredentials.basicAuthorization: base64 of
// email:passwordDigest, without "Basic ".
func (c credentials) basicAuthorization() string {
	return base64.StdEncoding.EncodeToString([]byte(c.email + ":" + c.digest))
}

// response is GatewayResponse: status, content type and body as text.
type response struct {
	status      int
	contentType string
	body        string
	location    string // the Location header, which registerAuthenticator reads
}

// successful is GatewayResponse.isSuccessful: a 2xx.
func (r response) successful() bool { return r.status >= 200 && r.status < 300 }

// gatewayClient is GatewayClient for one environment: base is its
// gateway.hosts.<env>.
type gatewayClient struct {
	base string
	http *http.Client

	mu     sync.Mutex
	tokens map[credentials]string // GatewayTokens
	logins int                    // calls of authenticate
}

func newClient(base string) *gatewayClient {
	return &gatewayClient{base: base, tokens: map[credentials]string{}, http: &http.Client{
		// registerAuthenticator reads the Location of the redirect itself.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// headers sets request headers; nil sets none.
type headers func(http.Header)

// exchange is GatewayClient.exchange: a call without a token. A body is sent
// as application/json, as every caller passes MediaType.APPLICATION_JSON.
func (c *gatewayClient) exchange(method, path string, set headers, body *string) response {
	var r io.Reader
	if body != nil {
		r = strings.NewReader(*body)
	}
	req, err := http.NewRequest(method, c.base+path, r)
	if err != nil {
		return response{status: -1, body: err.Error()}
	}
	if set != nil {
		set(req.Header)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		// GatewayUnavailableException
		return response{status: -1, body: err.Error()}
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return response{status: res.StatusCode, contentType: res.Header.Get("Content-Type"), body: string(data), location: res.Header.Get("Location")}
}

// attempt is GatewayClient.attempt: the call with the token RAW in
// Authorization, without "Bearer ".
func (c *gatewayClient) attempt(method, path, token string, set headers, body *string) response {
	return c.exchange(method, path, func(h http.Header) {
		if set != nil {
			set(h)
		}
		h.Set("Authorization", token)
	}, body)
}

// authenticated is GatewayClient.authenticated: the cached token, or a fresh
// one; on a 401 it authenticates once more and retries once.
func (c *gatewayClient) authenticated(cr credentials, method, path string, set headers, body *string) response {
	c.mu.Lock()
	token, ok := c.tokens[cr]
	c.mu.Unlock()
	if !ok {
		var failed *response
		if token, failed = c.authenticate(cr); failed != nil {
			return *failed
		}
	}
	first := c.attempt(method, path, token, set, body)
	if first.status != http.StatusUnauthorized {
		return first
	}
	fresh, failed := c.authenticate(cr)
	if failed != nil {
		return *failed
	}
	return c.attempt(method, path, fresh, set, body)
}

// authenticatedGet is GatewayClient.authenticatedGet.
func (c *gatewayClient) authenticatedGet(cr credentials, path string) response {
	return c.authenticated(cr, http.MethodGet, path, nil, nil)
}

// authenticatedGetQuery is GatewayClient.authenticatedGet with an encoded
// query: the values go as they are.
func (c *gatewayClient) authenticatedGetQuery(cr credentials, path string, encoded map[string]string) response {
	var q []string
	for k, v := range encoded {
		q = append(q, k+"="+v)
	}
	if len(q) > 0 {
		path += "?" + strings.Join(q, "&")
	}
	return c.authenticatedGet(cr, path)
}

// authenticatedPost is GatewayClient.authenticatedPost.
func (c *gatewayClient) authenticatedPost(cr credentials, path, json string) response {
	return c.authenticated(cr, http.MethodPost, path, nil, &json)
}

func flow(id, call string) string { return "/api/integration/flow/" + id + "/" + call }

// ---------------------------------------------------------------- authentication and users

// authenticate is GatewayClient.authenticate: GET /api/db/authenticate with
// the credentials and db: mongo; the token is the body. failed is the
// answer when it is not a 2xx (Java throws GatewayUnavailableException).
func (c *gatewayClient) authenticate(cr credentials) (token string, failed *response) {
	c.mu.Lock()
	c.logins++
	c.mu.Unlock()
	res := c.exchange(http.MethodGet, "/api/db/authenticate", func(h http.Header) {
		h.Set("Authorization", cr.basicAuthorization())
		h.Set("db", "mongo")
	}, nil)
	if !res.successful() {
		return "", &res
	}
	c.mu.Lock()
	c.tokens[cr] = res.body
	c.mu.Unlock()
	return res.body, nil
}

// validateTwoFactorCode is GatewayClient.validateTwoFactorCode: no token.
func (c *gatewayClient) validateTwoFactorCode(email, code string) response {
	body := `{"email":"` + email + `","token":"` + code + `"}`
	return c.exchange(http.MethodPost, "/api/authentication/validate", nil, &body)
}

// removeAuthenticator is GatewayClient.removeAuthenticator.
func (c *gatewayClient) removeAuthenticator(cr credentials) response {
	return c.authenticated(cr, http.MethodDelete, "/api/authentication/remove", nil, nil)
}

// registerAuthenticator is GatewayClient.registerAuthenticator: the Location
// of its answer is the QR code.
func (c *gatewayClient) registerAuthenticator(cr credentials, domainName string) response {
	return c.authenticated(cr, http.MethodGet, "/api/authentication/register", func(h http.Header) { h.Set("domainName", domainName) }, nil)
}

// sendEmail is GatewayClient.sendEmail: no token.
func (c *gatewayClient) sendEmail(emailJSON string) response {
	return c.exchange(http.MethodPost, "/api/email/send", nil, &emailJSON)
}

// ---------------------------------------------------------------- flow lifecycle

// shutdownTimeout is GatewayClient.shutdownTimeout.
func shutdownTimeout(force bool) string {
	if force {
		return "1"
	}
	return "5000"
}

// install is GatewayClient.install: Accept application/json and timeout.
func (c *gatewayClient) install(cr credentials, flowID, dilJSON string, force bool) response {
	return c.authenticated(cr, http.MethodPost, flow(flowID, "install"), func(h http.Header) {
		h.Set("Accept", "application/json")
		h.Set("timeout", shutdownTimeout(force))
	}, &dilJSON)
}

// uninstall is GatewayClient.uninstall: timeout, no Accept.
func (c *gatewayClient) uninstall(cr credentials, flowID string, force bool) response {
	return c.authenticated(cr, http.MethodDelete, flow(flowID, "uninstall"), func(h http.Header) { h.Set("timeout", shutdownTimeout(force)) }, nil)
}

// flowInfo is GatewayClient.flowInfo.
func (c *gatewayClient) flowInfo(cr credentials, flowID string) response {
	return c.authenticatedGet(cr, flow(flowID, "info"))
}

// flowStats is GatewayClient.flowStats: FullStats true and filter
// _throttling.
func (c *gatewayClient) flowStats(cr credentials, flowID string) response {
	return c.authenticated(cr, http.MethodGet, flow(flowID, "stats"), func(h http.Header) {
		h.Set("FullStats", "true")
		h.Set("filter", "_throttling")
	}, nil)
}

// suspend is GatewayClient.suspend.
func (c *gatewayClient) suspend(cr credentials, flowID string) response {
	return c.authenticatedGet(cr, flow(flowID, "pause"))
}

// resume is GatewayClient.resume.
func (c *gatewayClient) resume(cr credentials, flowID string) response {
	return c.authenticatedGet(cr, flow(flowID, "resume"))
}

// resetStats is GatewayClient.resetStats: the body {}.
func (c *gatewayClient) resetStats(cr credentials, flowID string) response {
	body := "{}"
	return c.authenticated(cr, http.MethodPost, flow(flowID, "stats/reset"), nil, &body)
}

// resources is GatewayClient.resources.
func (c *gatewayClient) resources(cr credentials) response {
	return c.authenticatedGet(cr, "/api/integration/stats")
}

// flowsStats is GatewayClient.flowsStats: no token.
func (c *gatewayClient) flowsStats() response {
	return c.exchange(http.MethodGet, "/api/integration/stats/flows", nil, nil)
}

// installedFlows is GatewayClient.installedFlows: no token.
func (c *gatewayClient) installedFlows() response {
	return c.exchange(http.MethodGet, "/api/integration/list/flows", nil, nil)
}

// installedFlowsByEndpoint is GatewayClient.installedFlowsByEndpoint.
func (c *gatewayClient) installedFlowsByEndpoint(cr credentials, name, scheme, tenant string) response {
	return c.authenticated(cr, http.MethodGet, "/api/integration/list/flows/endpoint", func(h http.Header) {
		if name != "" {
			h.Set("name", name)
		}
		if scheme != "" {
			h.Set("scheme", scheme)
		}
		h.Set("tenant", tenant)
	}, nil)
}

// cachedInstalledFlows is GatewayClient.cachedInstalledFlows.
func (c *gatewayClient) cachedInstalledFlows(cr credentials) response {
	return c.authenticatedGet(cr, "/api/cache/installed-flows")
}

// invalidateCache is GatewayClient.invalidateCache.
func (c *gatewayClient) invalidateCache(cr credentials) response {
	return c.authenticated(cr, http.MethodDelete, "/api/cache/invalidate", nil, nil)
}

// addCollectors is GatewayClient.addCollectors: no token.
func (c *gatewayClient) addCollectors(collectorsJSON string) response {
	return c.exchange(http.MethodPost, "/api/integration/collectors/add", nil, &collectorsJSON)
}

// removeCollectors is GatewayClient.removeCollectors: no token, a body on a
// DELETE.
func (c *gatewayClient) removeCollectors(collectorsJSON string) response {
	return c.exchange(http.MethodDelete, "/api/integration/collectors/remove", nil, &collectorsJSON)
}

// ---------------------------------------------------------------- runtime errors

// errors is GatewayClient.errors.
func (c *gatewayClient) errors(cr credentials) response {
	return c.authenticatedGet(cr, "/api/integration/list/errors")
}

// flowErrors is GatewayClient.flowErrors.
func (c *gatewayClient) flowErrors(cr credentials, flowID string) response {
	return c.authenticatedGet(cr, flow(flowID, "errors"))
}

// errorDetails is GatewayClient.errorDetails.
func (c *gatewayClient) errorDetails(cr credentials, flowID, stepID, uid string) response {
	return c.authenticated(cr, http.MethodGet, "/api/integration/flow/"+flowID+"/step/"+stepID+"/error", func(h http.Header) {
		h.Set("Accept", "application/json")
		h.Set("uid", uid)
	}, nil)
}

// ---------------------------------------------------------------- validations

// validateXslt is GatewayClient.validateXslt.
func (c *gatewayClient) validateXslt(cr credentials, formJSON string) response {
	return c.authenticatedPost(cr, "/api/validation/xslt", formJSON)
}

// validateFtp is GatewayClient.validateFtp.
func (c *gatewayClient) validateFtp(cr credentials, json string) response {
	return c.authenticatedPost(cr, "/api/validation/ftp", json)
}

// validateRegex is GatewayClient.validateRegex.
func (c *gatewayClient) validateRegex(cr credentials, json string) response {
	return c.authenticatedPost(cr, "/api/validation/regex", json)
}

// validateExpressions is GatewayClient.validateExpressions: IsPredicate only
// when given.
func (c *gatewayClient) validateExpressions(cr credentials, json, isPredicate string) response {
	return c.authenticated(cr, http.MethodPost, "/api/validation/expression", func(h http.Header) {
		if strings.TrimSpace(isPredicate) != "" {
			h.Set("IsPredicate", isPredicate)
		}
	}, &json)
}

// evaluateScript is GatewayClient.evaluateScript.
func (c *gatewayClient) evaluateScript(cr credentials, json string) response {
	return c.authenticatedPost(cr, "/api/validation/script", json)
}

// soapActions is GatewayClient.soapActions.
func (c *gatewayClient) soapActions(cr credentials, json string) response {
	return c.authenticatedPost(cr, "/api/integration/list/soap/action", json)
}

// validateUrl is GatewayClient.validateUrl.
func (c *gatewayClient) validateURL(cr credentials, encoded map[string]string) response {
	return c.authenticatedGetQuery(cr, "/api/validation/url", encoded)
}

// validateCertificate is GatewayClient.validateCertificate.
func (c *gatewayClient) validateCertificate(cr credentials, encoded map[string]string) response {
	return c.authenticatedGetQuery(cr, "/api/validation/certificate", encoded)
}

// validateCron is GatewayClient.validateCron.
func (c *gatewayClient) validateCron(cr credentials, encoded map[string]string) response {
	return c.authenticatedGetQuery(cr, "/api/validation/cron", encoded)
}

// validateJdbc is GatewayClient.validateJdbc.
func (c *gatewayClient) validateJdbc(cr credentials, encoded map[string]string) response {
	return c.authenticatedGetQuery(cr, "/api/validation/jdbc", encoded)
}

// catalogSchema is GatewayClient.catalogSchema.
func (c *gatewayClient) catalogSchema(cr credentials, kind, name string) response {
	return c.authenticatedGet(cr, "/api/integration/catalog/schema/"+kind+"/"+name)
}

// oauth2TokenInfo is GatewayClient.oauth2TokenInfo.
func (c *gatewayClient) oauth2TokenInfo(cr credentials, encoded map[string]string) response {
	return c.authenticatedGetQuery(cr, "/api/oauth2token/info", encoded)
}

// escape is a query value as the UI sends it, already encoded.
func escape(v string) string { return url.QueryEscape(v) }
