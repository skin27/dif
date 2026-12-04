package gateway

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	digestA = "$2a$12$AAAAAAAAAAAAAAAAAAAAAOw9n3eQ8b4wQyVQ8j0YxkS1sHn5mJ1cK"
	digestB = "$2a$12$BBBBBBBBBBBBBBBBBBBBBOw9n3eQ8b4wQyVQ8j0YxkS1sHn5mJ1cK"
)

func writeUsers(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// touch moves the modification time of path, so that a rewrite of the same
// size within the clock's resolution is seen.
func touch(t *testing.T, path string, d time.Duration) {
	t.Helper()
	at := time.Now().Add(d)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestUsersCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	writeUsers(t, path, `{"users":[{"email":"a@b.c","passwordDigest":"`+digestA+`"},{"email":"off@b.c","passwordDigest":"`+digestB+`","disabled":true}]}`)
	u, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		email, digest string
		want          bool
	}{
		{"a@b.c", digestA, true},
		{"a@b.c", digestB, false},
		{"A@b.c", digestA, false},
		{"a@b.c ", digestA, false},
		{"a@b.c", digestA + "x", false},
		{"a@b.c", "", false},
		{"off@b.c", digestB, false},
		{"nobody@b.c", digestA, false},
		{"nobody@b.c", dummyDigest, false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := u.Check(c.email, c.digest); got != c.want {
			t.Errorf("Check(%q, digest): %v", c.email, got)
		}
	}
	if u.Len() != 2 {
		t.Errorf("len %d", u.Len())
	}
}

func TestUsersFileInvalid(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"empty":          ``,
		"array":          `[]`,
		"no users":       `{}`,
		"users null":     `{"users":null}`,
		"unknown field":  `{"users":[],"admins":[]}`,
		"unknown user":   `{"users":[{"email":"a@b.c","passwordDigest":"` + digestA + `","role":"x"}]}`,
		"empty email":    `{"users":[{"email":"","passwordDigest":"` + digestA + `"}]}`,
		"empty digest":   `{"users":[{"email":"a@b.c","passwordDigest":""}]}`,
		"duplicate":      `{"users":[{"email":"a@b.c","passwordDigest":"` + digestA + `"},{"email":"a@b.c","passwordDigest":"` + digestB + `"}]}`,
		"two documents":  `{"users":[]}{"users":[]}`,
		"not json":       `users: []`,
		"digest not str": `{"users":[{"email":"a@b.c","passwordDigest":12}]}`,
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		writeUsers(t, path, content)
		_, err := Open(path)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), digestA) || strings.Contains(err.Error(), digestB) {
			t.Errorf("%s: error shows a digest: %v", name, err)
		}
	}
	if _, err := Open(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
	if _, err := Open(dir); err == nil {
		t.Error("directory accepted")
	}
	empty := filepath.Join(dir, "none.json")
	writeUsers(t, empty, `{"users":[]}`)
	if u, err := Open(empty); err != nil || u.Len() != 0 || u.Check("a@b.c", digestA) {
		t.Errorf("no users: %v", err)
	}
}

func TestUsersReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	writeUsers(t, path, `{"users":[{"email":"a@b.c","passwordDigest":"`+digestA+`"}]}`)
	u, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var reports []string
	u.Report = func(n int, err error) {
		if err != nil {
			reports = append(reports, "error: "+err.Error())
		} else {
			reports = append(reports, "ok")
		}
	}
	if !u.Check("a@b.c", digestA) || len(reports) != 0 {
		t.Fatalf("unchanged file: %v", reports)
	}

	// A new user, and a removed one.
	writeUsers(t, path, `{"users":[{"email":"new@b.c","passwordDigest":"`+digestB+`"}]}`)
	touch(t, path, time.Second)
	if !u.Check("new@b.c", digestB) || u.Check("a@b.c", digestA) {
		t.Fatal("edit not picked up")
	}
	if len(reports) != 1 || reports[0] != "ok" {
		t.Fatalf("reports: %v", reports)
	}

	// A broken edit keeps the users, and is reported once.
	writeUsers(t, path, `{"users":[{"email":"new@b.c"`)
	touch(t, path, 2*time.Second)
	for range 3 {
		if !u.Check("new@b.c", digestB) || u.Check("a@b.c", digestA) {
			t.Fatal("broken edit changed the users")
		}
	}
	if len(reports) != 2 || !strings.HasPrefix(reports[1], "error: ") {
		t.Fatalf("reports: %v", reports)
	}

	// A deleted file too.
	os.Remove(path)
	if !u.Check("new@b.c", digestB) || len(reports) != 3 || !strings.HasPrefix(reports[2], "error: ") {
		t.Fatalf("deleted file: %v", reports)
	}
	u.Check("new@b.c", digestB)
	if len(reports) != 3 {
		t.Fatalf("deleted file reported twice: %v", reports)
	}

	// Fixed: read again.
	writeUsers(t, path, `{"users":[{"email":"a@b.c","passwordDigest":"`+digestA+`","disabled":true}]}`)
	touch(t, path, 3*time.Second)
	if u.Check("a@b.c", digestA) || u.Check("new@b.c", digestB) || len(reports) != 4 || reports[3] != "ok" {
		t.Fatalf("fixed file: %v", reports)
	}
	for _, r := range reports {
		if strings.Contains(r, digestA) || strings.Contains(r, digestB) {
			t.Errorf("report shows a digest: %s", r)
		}
	}
}

func TestEnvelopeWrite(t *testing.T) {
	rec := httptest.NewRecorder()
	Write(rec, "application/json", 200, "/integration/flow/{flowId}/status", "started")
	body := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" ||
		!strings.HasPrefix(body, `{"id":"1","timestamp":"`) ||
		!strings.HasSuffix(body, `","status":200,"details":"successful","path":"/integration/flow/{flowId}/status","message":"started"}`) {
		t.Fatalf("json: %d %s", rec.Code, body)
	}
	stamp := strings.Split(body, `"`)[7]
	if _, err := time.Parse(TimestampFormat, stamp); err != nil {
		t.Errorf("timestamp %q: %v", stamp, err)
	}
	rec = httptest.NewRecorder()
	Write(rec, "application/json", 400, "/x", "no")
	if !strings.Contains(rec.Body.String(), `"status":400,"details":"failed. See the log for a complete stack trace"`) {
		t.Errorf("failure: %s", rec.Body.String())
	}
	for _, accept := range []string{"", "*/*", "text/plain", "application/json, text/plain", "application/xml"} {
		rec = httptest.NewRecorder()
		Write(rec, accept, 400, "/x", "no flow")
		if rec.Code != 400 || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" || rec.Body.String() != "no flow" {
			t.Errorf("accept %q: %d %q %q", accept, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}
}
