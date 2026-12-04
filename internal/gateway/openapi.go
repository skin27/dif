package gateway

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"net/http"
)

// openAPI is the OpenAPI description of the management API, written by hand:
// a route that changes, changes there too.
//
//go:embed openapi.json
var openAPI []byte

// swaggerUI is where the docs page loads Swagger UI from. DIF does not ship
// it: the browser fetches this one version and checks it against the hashes.
const (
	swaggerUI       = "https://unpkg.com/swagger-ui-dist@5.36.0/"
	swaggerUIScript = "sha384-fUpRgC19yPykTqzdrUbdAg8NTiu16NEKf9U12J+IJWCg8/1mEI8f2+PEIz60Wyd+"
	swaggerUIStyle  = "sha384-z/AtSaOHGn5MJ5auAHXUypohywlIWLBZo1jeGmhdpVIbCnFhxAH92cwdV41oyINc"
)

// docsScript starts Swagger UI on the description. A login that succeeds on
// the page authorizes the page with its token, which stays in the memory of
// the page only.
const docsScript = `
if (!window.SwaggerUIBundle) {
	document.getElementById("swagger-ui").textContent =
		"Swagger UI did not load from unpkg.com. The description of the API is at /openapi.json.";
} else {
	var ui = SwaggerUIBundle({
		url: "openapi.json",
		dom_id: "#swagger-ui",
		validatorUrl: null,
		responseInterceptor: function (res) {
			var token = "";
			if (res.ok && /\/api\/db\/authenticate$/.test(res.url)) {
				token = res.text;
			} else if (res.ok && /\/api\/authenticate$/.test(res.url) && res.body) {
				token = res.body.id_token;
			}
			if (token && typeof token === "string") {
				ui.preauthorizeApiKey("token", token);
			}
			return res;
		}
	});
}
`

const docsPage = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>DIF gateway API</title>
<link rel="stylesheet" href="` + swaggerUI + `swagger-ui.css" integrity="` + swaggerUIStyle + `" crossorigin="anonymous">
</head>
<body>
<div id="swagger-ui"></div>
<script src="` + swaggerUI + `swagger-ui-bundle.js" integrity="` + swaggerUIScript + `" crossorigin="anonymous"></script>
<script>` + docsScript + `</script>
</body>
</html>
`

// docsPolicy lets the docs page run Swagger UI and docsScript, and call
// nothing but the gateway that served it.
var docsPolicy = func() string {
	sum := sha256.Sum256([]byte(docsScript))
	return "default-src 'none'; script-src https://unpkg.com 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"'; style-src https://unpkg.com 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}()

// ServeOpenAPI answers with the OpenAPI description of the management API.
func ServeOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(openAPI)
}

// ServeDocs answers with a page that shows the description in Swagger UI,
// where its calls can be tried out against the gateway that serves the page.
func ServeDocs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", docsPolicy)
	w.Write([]byte(docsPage))
}
