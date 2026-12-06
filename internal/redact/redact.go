// Package redact says which headers of a message carry credentials, so that
// everything that shows a message (the log step, dif history and dif debug,
// the inspect routes of the monitoring listener) masks the same ones. It is
// the one list: a copy elsewhere would drift.
package redact

import "strings"

// credentialHeaders are the header names, in lower case, whose values carry
// credentials.
var credentialHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"set-cookie":          true,
	"x-api-key":           true,
	"api-key":             true,
	"x-auth-token":        true,
	"x-access-token":      true,
	"x-csrf-token":        true,
	"x-xsrf-token":        true,
}

// IsCredentialHeader reports whether a header of this name carries a
// credential, whose value is shown as ***. Case and surrounding spaces do not
// matter.
func IsCredentialHeader(name string) bool {
	return credentialHeaders[strings.ToLower(strings.TrimSpace(name))]
}
