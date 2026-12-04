package gateway

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// maxUsersBytes bounds the users file.
const maxUsersBytes = 4 << 20

// User is an entry of the users file. PasswordDigest is compared verbatim:
// it is what a client sends, not a password DIF hashes.
type User struct {
	Email          string `json:"email"`
	PasswordDigest string `json:"passwordDigest"`
	Disabled       bool   `json:"disabled"`
}

// dummyDigest is compared for an unknown email, so that it costs what a known
// one does; it has the length of a bcrypt digest and matches nothing a
// client can send as a digest of a user that does not exist.
const dummyDigest = "$2a$12$...................................................."

// stamp is what tells a changed file apart: its modification time and size.
type stamp struct {
	mod  time.Time
	size int64
	ok   bool
}

// Users are the users of the database login, read from a JSON file
// {"users":[{"email","passwordDigest","disabled"}]}. Check reads the file
// again when its modification time or size changed; a version that does not
// read keeps the previous users.
type Users struct {
	path string

	// Report, if set before the first Check, is told the outcome of every
	// reload: the number of users, or the error that kept the previous ones.
	// Errors never hold a digest.
	Report func(users int, err error)

	mu    sync.Mutex
	users map[string]User
	seen  stamp // of the version last read, or tried
}

// Open reads the users file at path.
func Open(path string) (*Users, error) {
	u := &Users{path: path}
	st, users, err := read(path)
	if err != nil {
		return nil, err
	}
	u.users, u.seen = users, st
	return u, nil
}

// Len returns the number of users.
func (u *Users) Len() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.users)
}

// Check reports whether email names an enabled user with digest. The digest
// is compared in constant time, for an unknown email too.
func (u *Users) Check(email, digest string) bool {
	u.mu.Lock()
	u.reload()
	user, known := u.users[email]
	u.mu.Unlock()
	want := user.PasswordDigest
	if !known {
		want = dummyDigest
	}
	match := subtle.ConstantTimeCompare([]byte(digest), []byte(want)) == 1
	return match && known && !user.Disabled
}

// reload reads the file again when it changed since it was last read or
// tried. u.mu is held.
func (u *Users) reload() {
	info, err := os.Stat(u.path)
	var current stamp
	if err == nil {
		current = stamp{info.ModTime(), info.Size(), true}
	}
	if current.ok == u.seen.ok && current.size == u.seen.size && current.mod.Equal(u.seen.mod) {
		return
	}
	u.seen = current
	if err != nil {
		u.report(0, fmt.Errorf("users file: %w", errors.Unwrap(err)))
		return
	}
	st, users, err := read(u.path)
	if err != nil {
		u.report(0, err)
		return
	}
	u.users, u.seen = users, st
	u.report(len(users), nil)
}

func (u *Users) report(n int, err error) {
	if u.Report != nil {
		u.Report(n, err)
	}
}

// read reads and checks a users file, with the stamp of what it read.
func read(path string) (stamp, map[string]User, error) {
	f, err := os.Open(path)
	if err != nil {
		return stamp{}, nil, fmt.Errorf("users file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return stamp{}, nil, errors.New("users file must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxUsersBytes+1))
	if err != nil || len(data) > maxUsersBytes {
		return stamp{}, nil, errors.New("cannot read the users file within its 4 MiB limit")
	}
	var file struct {
		Users []User `json:"users"`
	}
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return stamp{}, nil, errors.New("users file must be a JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&file); err != nil {
		return stamp{}, nil, fmt.Errorf("users file: %w", err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return stamp{}, nil, errors.New("users file: expected one JSON document")
	}
	if file.Users == nil {
		return stamp{}, nil, errors.New(`users file: "users" must be an array`)
	}
	users := make(map[string]User, len(file.Users))
	for i, user := range file.Users {
		switch {
		case user.Email == "":
			return stamp{}, nil, fmt.Errorf("users file: user %d has no email", i+1)
		case user.PasswordDigest == "":
			return stamp{}, nil, fmt.Errorf("users file: user %d has no passwordDigest", i+1)
		}
		if _, dup := users[user.Email]; dup {
			return stamp{}, nil, fmt.Errorf("users file: user %d repeats an email of an earlier user", i+1)
		}
		users[user.Email] = user
	}
	return stamp{info.ModTime(), info.Size(), true}, users, nil
}
