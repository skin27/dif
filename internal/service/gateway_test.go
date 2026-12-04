package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"dif/internal/gateway"
	stepdef "dif/steps/definition"
)

const (
	testPassword = "pa55-w0rd!"
	digestA      = "$2a$12$AAAAAAAAAAAAAAAAAAAAAOw9n3eQ8b4wQyVQ8j0YxkS1sHn5mJ1cK"
	digestB      = "$2a$12$BBBBBBBBBBBBBBBBBBBBBOw9n3eQ8b4wQyVQ8j0YxkS1sHn5mJ1cK"
	digestC      = "$2a$12$CCCCCCCCCCCCCCCCCCCCCOw9n3eQ8b4wQyVQ8j0YxkS1sHn5mJ1cK"
)

// gatewayEnv clears the environment of the gateway's logins for the test,
// then sets env.
func gatewayEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range []string{GatewayUsernameEnv, GatewayPasswordEnv, GatewaySecretEnv} {
		for _, v := range []string{name, name + "_FILE"} {
			t.Setenv(v, "")
			os.Unsetenv(v)
		}
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

// usersFile writes a users file and returns its path.
func usersFile(t *testing.T, path, content string) string {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "users.json")
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

const testUsers = `{"users":[
	{"email":"a@b.c","passwordDigest":"` + digestA + `"},
	{"email":"off@b.c","passwordDigest":"` + digestB + `","disabled":true},
	{"email":"c@d.e","passwordDigest":"` + digestC + `"}]}`

// call answers a request of h; headers are name, value pairs.
func call(h http.Handler, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func loginBody(username, password string, remember bool) string {
	data, _ := json.Marshal(map[string]any{"username": username, "password": password, "rememberMe": remember})
	return string(data)
}

// segment decodes segment i of a token as JSON.
func segment(t *testing.T, token string, i int) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d segments", len(parts))
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[i])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// apiLogin logs in with the API login and returns the token.
func apiLogin(t *testing.T, h http.Handler, remember bool) string {
	t.Helper()
	rec := call(h, "POST", "/api/authenticate", loginBody("admin", testPassword, remember), "Content-Type", "application/json")
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &answer) != nil || answer.IDToken == "" {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	return answer.IDToken
}

// dbLogin logs in with the database login and returns the token.
func dbLogin(t *testing.T, h http.Handler, email, digest string) string {
	t.Helper()
	rec := call(h, "GET", "/api/db/authenticate", "", "Authorization", base64.StdEncoding.EncodeToString([]byte(email+":"+digest)), "db", "mongo")
	if rec.Code != 200 {
		t.Fatalf("db login %s: %d %s", email, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// noSecrets fails the test when the logs hold one of secrets.
func noSecrets(t *testing.T, logs string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(logs, s) {
			t.Errorf("the logs hold a secret (%.12s...)", s)
		}
	}
	if strings.Contains(logs, "Authorization") {
		t.Error("the logs name an Authorization header")
	}
}

func TestGatewayAPILogin(t *testing.T) {
	gatewayEnv(t, map[string]string{GatewayPasswordEnv: testPassword})
	logs := &lockedBuffer{}
	s, _, stop := startGateway(t, logs, nil)
	h := s.GatewayHandler()

	before := time.Now().Unix()
	rec := call(h, "POST", "/api/authenticate", loginBody("admin", testPassword, false))
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" || json.Unmarshal(rec.Body.Bytes(), &answer) != nil {
		t.Fatalf("login: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	token := answer.IDToken
	if rec.Header().Get("Authorization") != "Bearer "+token || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers: %v", rec.Header())
	}
	if h := segment(t, token, 0); h["alg"] != "HS512" || h["typ"] != "JWT" {
		t.Errorf("header: %v", h)
	}
	claims := segment(t, token, 1)
	iat, exp := claims["iat"].(float64), claims["exp"].(float64)
	if claims["sub"] != "admin" || claims["auth"] != "ROLE_ADMIN ROLE_USER" || int64(iat) < before || exp-iat != (24*time.Hour).Seconds() {
		t.Errorf("claims: %v", claims)
	}
	remembered := apiLogin(t, h, true)
	if c := segment(t, remembered, 1); c["exp"].(float64)-c["iat"].(float64) != (30 * 24 * time.Hour).Seconds() {
		t.Errorf("rememberMe claims: %v", c)
	}

	unauthorized := `{"title":"Unauthorized","status":401,"detail":"Bad credentials"}` + "\n"
	for name, body := range map[string]string{
		"wrong password":       loginBody("admin", testPassword+"x", false),
		"password prefix":      loginBody("admin", testPassword[:5], false),
		"wrong user":           loginBody("root", testPassword, false),
		"user of another case": loginBody("Admin", testPassword, false),
	} {
		rec := call(h, "POST", "/api/authenticate", body)
		if rec.Code != 401 || rec.Body.String() != unauthorized || rec.Header().Get("Authorization") != "" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	for name, body := range map[string]string{
		"empty user":          loginBody("", testPassword, false),
		"long user":           loginBody(strings.Repeat("u", 51), testPassword, false),
		"short password":      loginBody("admin", "abc", false),
		"long password":       loginBody("admin", strings.Repeat("p", 101), false),
		"no password":         `{"username":"admin"}`,
		"no user":             `{"password":"` + testPassword + `"}`,
		"user not a string":   `{"username":1,"password":"` + testPassword + `"}`,
		"remember not a bool": `{"username":"admin","password":"` + testPassword + `","rememberMe":"yes"}`,
		"array":               `[]`,
		"not JSON":            `username=admin`,
		"empty":               ``,
		"two objects":         loginBody("admin", testPassword, false) + `{}`,
	} {
		if rec := call(h, "POST", "/api/authenticate", body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	big := `{"username":"admin","password":"` + testPassword + `","x":"` + strings.Repeat("x", 70<<10) + `"}`
	if rec := call(h, "POST", "/api/authenticate", big); rec.Code != 413 {
		t.Errorf("oversized body: %d", rec.Code)
	}
	if rec := call(h, "PUT", "/api/authenticate", loginBody("admin", testPassword, false)); rec.Code != 401 {
		t.Errorf("PUT login without a token: %d", rec.Code)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	noSecrets(t, out, testPassword, token, remembered)
	if !strings.Contains(out, `"msg":"gateway login","login":"api","user":"admin"`) || !strings.Contains(out, `"msg":"gateway login failed","login":"api","user":"root"`) {
		t.Errorf("login attempts not logged:\n%s", out)
	}
}

func TestGatewayAPILoginWithoutPassword(t *testing.T) {
	gatewayEnv(t, nil)
	s, _, stop := startGateway(t, nil, nil)
	defer stop()
	for _, password := range []string{"admin", testPassword, "    "} {
		if rec := call(s.GatewayHandler(), "POST", "/api/authenticate", loginBody("admin", password, false)); rec.Code != 401 {
			t.Errorf("no password configured, %q: %d", password, rec.Code)
		}
	}
	gatewayEnv(t, map[string]string{GatewayPasswordEnv: ""})
	s2, _, stop2 := startGateway(t, nil, nil)
	defer stop2()
	if rec := call(s2.GatewayHandler(), "POST", "/api/authenticate", loginBody("admin", "    ", false)); rec.Code != 401 {
		t.Errorf("empty password configured: %d", rec.Code)
	}
}

func TestGatewayDBLogin(t *testing.T) {
	gatewayEnv(t, nil)
	logs := &lockedBuffer{}
	users := usersFile(t, "", testUsers)
	s, _, stop := startGateway(t, logs, nil, "--gateway-users", users)
	h := s.GatewayHandler()
	auth := func(email, digest string) string {
		return base64.StdEncoding.EncodeToString([]byte(email + ":" + digest))
	}

	rec := call(h, "GET", "/api/db/authenticate", "", "Authorization", auth("a@b.c", digestA), "db", "mongo")
	token := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("db login: %d %v %s", rec.Code, rec.Header(), token)
	}
	if h := segment(t, token, 0); h["alg"] != "HS256" {
		t.Errorf("header: %v", h)
	}
	claims := segment(t, token, 1)
	exp := claims["exp"].(float64)
	if sub, _ := claims["sub"].(string); !regexp.MustCompile(`^[A-Za-z0-9]{10}$`).MatchString(sub) || claims["name"] != "a@b.c" || claims["scope"] != "role" ||
		exp < float64(time.Now().Add(23*time.Hour).Unix()) || exp > float64(time.Now().Add(24*time.Hour+time.Minute).Unix()) {
		t.Errorf("claims: %v", claims)
	}
	if rec := call(h, "GET", "/api/db/authenticate", "", "Authorization", auth("c@d.e", digestC), "DB", "MONGO"); rec.Code != 200 {
		t.Errorf("db MONGO: %d", rec.Code)
	}

	for name, headers := range map[string][]string{
		"no db header":          {"Authorization", auth("a@b.c", digestA)},
		"other db":              {"Authorization", auth("a@b.c", digestA), "db", "postgres"},
		"no authorization":      {"db", "mongo"},
		"not base64":            {"Authorization", "a@b.c:" + digestA, "db", "mongo"},
		"basic prefix":          {"Authorization", "Basic " + auth("a@b.c", digestA), "db", "mongo"},
		"no colon":              {"Authorization", base64.StdEncoding.EncodeToString([]byte("a@b.c")), "db", "mongo"},
		"three parts":           {"Authorization", auth("a@b.c", digestA+":x"), "db", "mongo"},
		"empty email":           {"Authorization", auth("", digestA), "db", "mongo"},
		"empty digest":          {"Authorization", auth("a@b.c", ""), "db", "mongo"},
		"unknown user":          {"Authorization", auth("x@b.c", digestA), "db", "mongo"},
		"disabled user":         {"Authorization", auth("off@b.c", digestB), "db", "mongo"},
		"digest of other user":  {"Authorization", auth("a@b.c", digestC), "db", "mongo"},
		"email of another case": {"Authorization", auth("A@b.c", digestA), "db", "mongo"},
	} {
		rec := call(h, "GET", "/api/db/authenticate", "", headers...)
		if rec.Code != 401 || rec.Body.String() != "Invalid authentication" || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body.String())
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	noSecrets(t, out, digestA, digestB, digestC, token)
	if !strings.Contains(out, `"msg":"gateway login","login":"db","user":"a@b.c"`) || !strings.Contains(out, `"msg":"gateway login failed","login":"db","user":"off@b.c"`) {
		t.Errorf("login attempts not logged:\n%s", out)
	}

	// Without a users file, nobody logs in.
	gatewayEnv(t, nil)
	s, _, stop = startGateway(t, nil, nil)
	defer stop()
	if rec := call(s.GatewayHandler(), "GET", "/api/db/authenticate", "", "Authorization", auth("a@b.c", digestA), "db", "mongo"); rec.Code != 401 {
		t.Errorf("no users file: %d", rec.Code)
	}
}

func TestGatewayTokenCheck(t *testing.T) {
	gatewayEnv(t, map[string]string{GatewayPasswordEnv: testPassword})
	s, _, stop := startGateway(t, nil, nil, "--gateway-users", usersFile(t, "", testUsers))
	defer stop()
	h := s.GatewayHandler()
	api, db := apiLogin(t, h, false), dbLogin(t, h, "a@b.c", digestA)

	type account struct {
		Login       string   `json:"login"`
		Authorities []string `json:"authorities"`
		Activated   bool     `json:"activated"`
	}
	for _, tc := range []struct {
		token, name, authorities string
	}{{api, "admin", "ROLE_ADMIN ROLE_USER"}, {db, "a@b.c", "ROLE_USER"}} {
		for _, header := range []string{tc.token, "Bearer " + tc.token, "bearer " + tc.token, "BEARER " + tc.token, "  Bearer   " + tc.token + "  "} {
			rec := call(h, "GET", "/api/authenticate", "", "Authorization", header)
			if rec.Code != 200 || rec.Body.String() != tc.name || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Errorf("GET /api/authenticate as %s: %d %q", tc.name, rec.Code, rec.Body.String())
			}
			rec = call(h, "GET", "/api/account", "", "Authorization", header)
			var a account
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &a) != nil || a.Login != tc.name || strings.Join(a.Authorities, " ") != tc.authorities || !a.Activated {
				t.Errorf("GET /api/account as %s: %d %s", tc.name, rec.Code, rec.Body.String())
			}
		}
	}

	now := time.Now()
	expired, _ := gateway.Sign("HS512", s.auth.key, map[string]any{"sub": "admin", "auth": "ROLE_ADMIN", "exp": now.Add(-time.Second).Unix()})
	otherKey, _ := gateway.Sign("HS512", []byte(strings.Repeat("o", 64)), map[string]any{"sub": "admin", "auth": "ROLE_ADMIN", "exp": now.Add(time.Hour).Unix()})
	anonymous, _ := gateway.Sign("HS512", s.auth.key, map[string]any{"sub": "admin", "exp": now.Add(time.Hour).Unix()})
	parts := strings.Split(api, ".")
	none := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + parts[1] + "."
	tampered := parts[0] + "." + parts[1] + "." + strings.Map(func(r rune) rune {
		if r == 'A' {
			return 'B'
		}
		return 'A'
	}, parts[2][:1]) + parts[2][1:]
	var reference string
	for name, header := range map[string]string{
		"no header":     "",
		"garbage":       "garbage",
		"bearer only":   "Bearer",
		"bearer empty":  "Bearer   ",
		"basic":         "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+testPassword)),
		"tampered":      tampered,
		"expired":       expired,
		"alg none":      none,
		"other key":     otherKey,
		"no identity":   anonymous,
		"token twice":   "Bearer " + api + " " + api,
		"bearer bearer": "Bearer Bearer " + api,
	} {
		for _, path := range []string{"/api/account", "/api/authenticate"} {
			rec := call(h, "GET", path, "", "Authorization", header)
			if reference == "" {
				reference = rec.Body.String()
			}
			if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != "Bearer" || rec.Body.String() != reference {
				t.Errorf("%s on %s: %d %v %q", name, path, rec.Code, rec.Header(), rec.Body.String())
			}
		}
	}

	// Unknown paths: under /api/ a token comes first, outside it they are
	// plain 404s.
	for _, tc := range []struct {
		method, path, token string
		want                int
	}{
		{"GET", "/api/nothing/here", "", 401},
		{"POST", "/api/nothing/here", "", 401},
		{"GET", "/api", "", 401},
		{"GET", "/api/nothing/here", api, 404},
		{"GET", "/api/nothing/here", db, 404},
		{"GET", "/nothing", "", 404},
		{"GET", "/", "", 404},
		{"DELETE", "/api/account", "", 401},
		{"DELETE", "/api/account", api, 405},
	} {
		rec := call(h, tc.method, tc.path, "", "Authorization", tc.token)
		if rec.Code != tc.want {
			t.Errorf("%s %s with token %v: %d, want %d", tc.method, tc.path, tc.token != "", rec.Code, tc.want)
		}
	}
	// A token is checked before any body is read: a body over the cap
	// without a token is a 401, not a 413.
	if rec := call(h, "POST", "/api/nothing", strings.Repeat("x", 5<<20)); rec.Code != 401 {
		t.Errorf("large body without a token: %d", rec.Code)
	}
}

func TestGatewayPublicPatterns(t *testing.T) {
	gatewayEnv(t, map[string]string{GatewayPasswordEnv: testPassword})
	s, _, stop := startGateway(t, nil, nil,
		"--gateway-public", "GET /api/integration/stats/flows",
		"--gateway-public", "DELETE  /api/integration/collectors/remove",
		"--gateway-public", "DELETE /api/integration/standin/remove",
		"--gateway-public", "POST /api/authenticate")
	defer stop()
	ok := func(w http.ResponseWriter, r *http.Request) {
		id, authenticated := gatewayUser(r)
		fmt.Fprintf(w, "%v %s", authenticated, id.Name)
	}
	h := s.gatewayHandler(func(mux *http.ServeMux) {
		// GET /api/integration/stats/flows and DELETE
		// /api/integration/collectors/remove are real routes; the stand-ins
		// tell who a request is authenticated as.
		mux.HandleFunc("POST /api/integration/stats/flows", ok)
		mux.HandleFunc("DELETE /api/integration/standin/remove", ok)
		mux.HandleFunc("GET /api/integration/secret", ok)
	})
	token := apiLogin(t, h, false)
	for _, tc := range []struct {
		method, path, token string
		want                int
		body                string
	}{
		{"GET", "/api/integration/stats/flows", "", 200, "[]"},
		{"HEAD", "/api/integration/stats/flows", "", 200, ""},
		{"GET", "/api/integration/stats/flows", token, 200, "[]"},
		{"POST", "/api/integration/stats/flows", "", 401, ""},
		{"POST", "/api/integration/stats/flows", token, 200, "true admin"},
		{"DELETE", "/api/integration/standin/remove", "", 200, "false "},
		{"DELETE", "/api/integration/standin/remove", token, 200, "true admin"},
		{"DELETE", "/api/integration/collectors/remove", "", 200, collectorsIgnored},
		{"GET", "/api/integration/collectors/remove", "", 401, ""},
		{"POST", "/api/integration/collectors/add", "", 401, ""},
		{"GET", "/api/integration/secret", "", 401, ""},
		{"GET", "/api/integration/stats/flows/x", "", 401, ""},
		{"GET", "/api/integration/stats", "", 401, ""},
		{"GET", "/api/account", "", 401, ""},
	} {
		rec := call(h, tc.method, tc.path, "", "Authorization", tc.token)
		if rec.Code != tc.want || tc.body != "" && rec.Body.String() != tc.body {
			t.Errorf("%s %s with token %v: %d %q", tc.method, tc.path, tc.token != "", rec.Code, rec.Body.String())
		}
	}
	// A path that the mux cleans is redirected, never served without a token.
	if rec := call(h, "GET", "/x/../api/integration/secret", ""); rec.Code/100 != 3 {
		t.Errorf("unclean path: %d", rec.Code)
	}
}

func TestGatewayOptionsOfLogins(t *testing.T) {
	none := func(string) string { return "" }
	for _, args := range [][]string{
		{"--gateway-users", "users.json", "--file", "a.json"},
		{"--gateway-public", "GET /api/x", "--file", "a.json"},
	} {
		if _, err := ParseOptions(args, none, false); err == nil || !strings.Contains(err.Error(), "require gateway-address") {
			t.Errorf("%v: %v", args, err)
		}
	}
	for name, value := range map[string]string{"DIF_GATEWAY_USERS": "users.json", "DIF_GATEWAY_PUBLIC": `["GET /api/x"]`} {
		env := func(k string) string { return map[string]string{name: value, "DIF_FILES": `["a.json"]`}[k] }
		if _, err := ParseOptions(nil, env, false); err == nil || !strings.Contains(err.Error(), "require gateway-address") {
			t.Errorf("%s without a gateway: %v", name, err)
		}
	}
	env := func(k string) string {
		return map[string]string{"DIF_GATEWAY_ADDRESS": ":9090", "DIF_GATEWAY_USERS": "env.json", "DIF_GATEWAY_PUBLIC": `["GET /api/a","DELETE /api/b"]`}[k]
	}
	o, err := ParseOptions(nil, env, false)
	if err != nil || o.GatewayUsers != "env.json" || strings.Join(o.GatewayPublic, "|") != "GET /api/a|DELETE /api/b" {
		t.Errorf("from the environment: %+v, %v", o, err)
	}
	o, err = ParseOptions([]string{"--gateway-users", "flag.json", "--gateway-public", "PUT /api/c", "--gateway-public=GET /api/d"}, env, false)
	if err != nil || o.GatewayUsers != "flag.json" || strings.Join(o.GatewayPublic, "|") != "PUT /api/c|GET /api/d" {
		t.Errorf("flags over environment: %+v, %v", o, err)
	}
	if _, err := ParseOptions(nil, func(k string) string {
		return map[string]string{"DIF_GATEWAY_ADDRESS": ":9090", "DIF_GATEWAY_PUBLIC": "GET /api/a"}[k]
	}, false); err == nil || !strings.Contains(err.Error(), "DIF_GATEWAY_PUBLIC must be a JSON string array") {
		t.Errorf("public not JSON: %v", err)
	}
	config := filepath.Join(t.TempDir(), "service.json")
	if err := os.WriteFile(config, []byte(`{"gatewayAddress":":6060","gatewayUsers":"config.json","gatewayPublic":["GET /api/e"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if o, err := ParseOptions([]string{"--config", config}, none, false); err != nil || o.GatewayUsers != "config.json" || len(o.GatewayPublic) != 1 {
		t.Errorf("from the configuration: %+v, %v", o, err)
	}
	if _, err := ParseOptions([]string{"--gateway-address", ":8080", "--gateway-users", " "}, none, false); err == nil {
		t.Error("blank users file accepted")
	}
	for _, pattern := range []string{
		"", "GET", "/api/x", "GET /x", "GET /apix", "GET /api", "get /api/x", "FETCH /api/x", "GET example.com/api/x",
		"GET /api/x extra", "GET /api/{", "GET /api/{a}/{a}", "GET /api/{a...}/x", "GET /api/x/../y",
	} {
		_, err := ParseOptions([]string{"--gateway-address", ":8080", "--gateway-public", pattern}, none, false)
		if err == nil || !strings.Contains(err.Error(), "gateway-public") {
			t.Errorf("pattern %q: %v", pattern, err)
		}
	}
	for _, patterns := range [][]string{{"GET /api/a", "GET /api/a"}, {"GET /api/{a}/x", "GET /api/x/{b}"}} {
		args := []string{"--gateway-address", ":8080"}
		for _, p := range patterns {
			args = append(args, "--gateway-public", p)
		}
		if _, err := ParseOptions(args, none, false); err == nil || !strings.Contains(err.Error(), "gateway-public") {
			t.Errorf("patterns %q: %v", patterns, err)
		}
	}
	for _, pattern := range []string{"GET /api/db/authenticate", "GET /api/integration/flow/{flowId}/status", "HEAD /api/", "POST /api/{rest...}"} {
		if _, err := ParseOptions([]string{"--gateway-address", ":8080", "--gateway-public", pattern}, none, false); err != nil {
			t.Errorf("pattern %q: %v", pattern, err)
		}
	}
	// validate has no gateway mode: not the flags, not the variables, not the configuration.
	for _, flag := range []string{"--gateway-users", "--gateway-public"} {
		if _, err := ParseOptions([]string{flag, "x", "--file", "a.json"}, none, true); err == nil || !strings.Contains(err.Error(), "unknown option "+flag) {
			t.Errorf("validate with %s: %v", flag, err)
		}
	}
	if o, err := ParseOptions([]string{"--config", config, "--file", "a.json"}, env, true); err != nil || o.GatewayUsers != "" || o.GatewayPublic != nil {
		t.Errorf("validate with gateway logins configured: %+v, %v", o, err)
	}
	for _, s := range []string{"--gateway-users", "--gateway-public", GatewayUsernameEnv, GatewayPasswordEnv, GatewaySecretEnv} {
		if !strings.Contains(Usage, s) {
			t.Errorf("usage does not name %s", s)
		}
	}
}

func TestGatewaySecrets(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(args ...string) error {
		o := options(t, append([]string{"--gateway-address", "127.0.0.1:0"}, args...)...)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return New(o, io.Discard).Run(ctx)
	}
	gatewayEnv(t, map[string]string{GatewaySecretEnv: strings.Repeat("s", 31)})
	if err := run(); err == nil || !strings.Contains(err.Error(), "at least 32 bytes") || strings.Contains(err.Error(), strings.Repeat("s", 31)) {
		t.Errorf("short secret: %v", err)
	}
	gatewayEnv(t, map[string]string{GatewaySecretEnv: ""})
	if err := run(); err == nil || !strings.Contains(err.Error(), "at least 32 bytes") {
		t.Errorf("empty secret: %v", err)
	}
	gatewayEnv(t, map[string]string{GatewayPasswordEnv + "_FILE": filepath.Join(dir, "missing")})
	if err := run(); err == nil || !strings.Contains(err.Error(), GatewayPasswordEnv+"_FILE") {
		t.Errorf("missing password file: %v", err)
	}
	gatewayEnv(t, nil)
	if err := run("--gateway-users", filepath.Join(dir, "missing.json")); err == nil || !strings.Contains(err.Error(), "users file") {
		t.Errorf("missing users file: %v", err)
	}
	if err := run("--gateway-users", write("bad.json", `{"users":[{"email":"a@b.c","passwordDigest":"`+digestA+`","x":1}]}`)); err == nil || strings.Contains(err.Error(), digestA) {
		t.Errorf("invalid users file: %v", err)
	}

	key := strings.Repeat("k", 40)
	gatewayEnv(t, map[string]string{
		GatewayUsernameEnv + "_FILE": write("user", "operator\n"),
		GatewayPasswordEnv + "_FILE": write("password", testPassword+"\r\n"),
		GatewaySecretEnv + "_FILE":   write("secret", key+"\n"),
	})
	s, _, stop := startGateway(t, nil, nil)
	defer stop()
	rec := call(s.GatewayHandler(), "POST", "/api/authenticate", loginBody("operator", testPassword, false))
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &answer) != nil {
		t.Fatalf("login with _FILE secrets: %d %s", rec.Code, rec.Body.String())
	}
	if claims, err := gateway.Verify(answer.IDToken, []byte(key), time.Now()); err != nil || claims.String("sub") != "operator" {
		t.Errorf("token not signed with the secret of the file: %v %v", claims, err)
	}
	if rec := call(s.GatewayHandler(), "POST", "/api/authenticate", loginBody("admin", testPassword, false)); rec.Code != 401 {
		t.Errorf("default user name with a configured one: %d", rec.Code)
	}
}

func TestGatewayUsersFileReloads(t *testing.T) {
	gatewayEnv(t, nil)
	logs := &lockedBuffer{}
	path := usersFile(t, "", testUsers)
	s, _, stop := startGateway(t, logs, nil, "--gateway-users", path)
	defer stop()
	h := s.GatewayHandler()
	login := func(email, digest string) int {
		return call(h, "GET", "/api/db/authenticate", "", "Authorization", base64.StdEncoding.EncodeToString([]byte(email+":"+digest)), "db", "mongo").Code
	}
	edit := func(content string, shift time.Duration) {
		usersFile(t, path, content)
		at := time.Now().Add(shift)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if login("a@b.c", digestA) != 200 || login("new@b.c", digestB) != 401 {
		t.Fatal("before the edit")
	}
	edit(`{"users":[{"email":"new@b.c","passwordDigest":"`+digestB+`"}]}`, time.Second)
	if login("new@b.c", digestB) != 200 || login("a@b.c", digestA) != 401 {
		t.Error("after the edit")
	}
	edit(`{"users":[{"email":"broken@b.c","passwordDigest":"`, 2*time.Second)
	if login("new@b.c", digestB) != 200 || login("broken@b.c", digestA) != 401 || login("a@b.c", digestA) != 401 {
		t.Error("after a broken edit")
	}
	out := logs.String()
	if strings.Count(out, "gateway users file not reloaded") != 1 || strings.Count(out, "gateway users file reloaded") != 1 {
		t.Errorf("reloads not logged once each:\n%s", out)
	}
	noSecrets(t, out, digestA, digestB, digestC)
}

func TestGatewayListener(t *testing.T) {
	gatewayEnv(t, map[string]string{GatewayPasswordEnv: testPassword})
	logs := &lockedBuffer{}
	s, _, stop := startGateway(t, logs, nil)
	addr := s.GatewayAddr()
	if addr == nil {
		t.Fatal("no gateway address")
	}
	resp, err := http.Post("http://"+addr.String()+"/api/authenticate", "application/json", strings.NewReader(loginBody("admin", testPassword, false)))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(body, &answer) != nil {
		t.Fatalf("login over TCP: %d %s", resp.StatusCode, body)
	}
	req, _ := http.NewRequest("GET", "http://"+addr.String()+"/api/account", nil)
	req.Header.Set("Authorization", answer.IDToken)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("account over TCP: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}

	// A second service on the same address fails startup.
	o := options(t, "--gateway-address", addr.String())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(o, io.Discard).Run(ctx); err == nil || !strings.Contains(err.Error(), "gateway listener") {
		t.Errorf("second service: %v", err)
	}

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp", addr.String(), 3*time.Second); err == nil {
		conn.Close()
		t.Error("the listener is still open after shutdown")
	}
	out := logs.String()
	if !strings.Contains(out, `"msg":"gateway listener started","address":"`+addr.String()+`","api_login":true,"db_login":false,"public_patterns":0`) {
		t.Errorf("startup not logged:\n%s", out)
	}
	noSecrets(t, out, testPassword, answer.IDToken)
}

func TestNoGatewayListenerWithoutGatewayAddress(t *testing.T) {
	gatewayEnv(t, map[string]string{GatewayPasswordEnv: testPassword})
	source := register(t, stepdef.Source, controlledSource{fail: make(chan struct{})})
	path := writeFlow(t, t.TempDir(), "flow.json", "flow", source, nil, nil)
	s := New(options(t, "--file", path, "--shutdown-timeout=1s"), io.Discard)
	cancel, done := startService(t, s)
	await(t, func() bool { ready, _, _, _ := s.snapshot(); return ready })
	if s.GatewayAddr() != nil {
		t.Error("a service without a gateway address listens")
	}
	if rec := call(s.GatewayHandler(), "POST", "/api/authenticate", loginBody("admin", testPassword, false)); rec.Code != 401 {
		t.Errorf("login outside gateway mode: %d", rec.Code)
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
}
