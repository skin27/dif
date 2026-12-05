package cli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRemoteServiceCallIsBounded(t *testing.T) {
	const secret = "secret-payload"
	tests := []struct {
		name    string
		handler func(w http.ResponseWriter, release <-chan struct{})
		want    string // in the error; "" for none
		timeout bool   // the error is a timeout
	}{
		{"answer", func(w http.ResponseWriter, _ <-chan struct{}) { w.Write([]byte(`{"ok":true}`)) }, "", false},
		{"answer at the limit", func(w http.ResponseWriter, _ <-chan struct{}) { w.Write([]byte(strings.Repeat("x", 64))) }, "", false},
		{"no answer", func(w http.ResponseWriter, release <-chan struct{}) { <-release }, "the service at ADDRESS did not answer within 50ms", true},
		{"answer stalls", func(w http.ResponseWriter, release <-chan struct{}) {
			w.Write([]byte(secret))
			w.(http.Flusher).Flush()
			<-release
		}, "the answer of the service at ADDRESS did not arrive within 50ms", true},
		{"answer too large", func(w http.ResponseWriter, _ <-chan struct{}) { w.Write([]byte(strings.Repeat(secret, 10))) }, "the answer of the service at ADDRESS is larger than 64 bytes", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { tt.handler(w, release) }))
			defer srv.Close()
			defer close(release) // before Close, which waits for the handler

			address := strings.TrimPrefix(srv.URL, "http://")
			s := newRemoteService(address, 50*time.Millisecond)
			s.limit = 64
			req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			_, body, err := s.call(req)
			if took := time.Since(began); took > 5*time.Second {
				t.Fatalf("call took %s with a 50ms timeout", took)
			}
			if tt.want == "" {
				if err != nil || len(body) == 0 {
					t.Fatalf("call = %q, %v; want the answer", body, err)
				}
				return
			}
			want := strings.ReplaceAll(tt.want, "ADDRESS", address)
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Fatalf("err = %v, want %s", err, want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("err = %v: contains the answer", err)
			}
			if got := errors.Is(err, context.DeadlineExceeded); got != tt.timeout {
				t.Errorf("err is a timeout = %v, want %v", got, tt.timeout)
			}
		})
	}
}

// TestRemoteServiceStopsReadingAtTheLimit checks that an oversized answer is
// cut at the limit: the service cannot write all of it.
func TestRemoteServiceStopsReadingAtTheLimit(t *testing.T) {
	const chunks = 1024 // of 64 KiB: 64 MiB in all
	complete := make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 64<<10)
		for range chunks {
			if _, err := w.Write(chunk); err != nil {
				complete <- false
				return
			}
		}
		complete <- true
	}))
	defer srv.Close()
	s := newRemoteService("service", 10*time.Second)
	s.limit = 1 << 10
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.call(req); err == nil || !strings.Contains(err.Error(), "larger than 1024 bytes") {
		t.Fatalf("err = %v, want larger than 1024 bytes", err)
	}
	if <-complete {
		t.Error("the whole answer was read; want it cut at the limit")
	}
}

func TestNewRemoteServiceReadsAtMostTheSharedCap(t *testing.T) {
	s := newRemoteService("service", time.Minute)
	if s.limit != maxServiceAnswer || s.client.Timeout != time.Minute {
		t.Errorf("service = limit %d, timeout %s; want %d, 1m", s.limit, s.client.Timeout, maxServiceAnswer)
	}
}
