package redact

import "testing"

func TestIsCredentialHeader(t *testing.T) {
	for name, want := range map[string]bool{
		"Authorization": true, "authorization": true, " Proxy-Authorization ": true, "Cookie": true, "Set-Cookie": true,
		"X-Api-Key": true, "api-key": true, "X-Auth-Token": true, "x-access-token": true, "X-CSRF-Token": true, "x-xsrf-token": true,
		"Content-Type": false, "orderId": false, "token": false, "X-Vendor-Secret": false, "": false, "metadata.inbound": false,
	} {
		if got := IsCredentialHeader(name); got != want {
			t.Errorf("IsCredentialHeader(%q) = %v, want %v", name, got, want)
		}
	}
}
