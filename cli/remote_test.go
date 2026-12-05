package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
// cut at the limit: call reads at most limit+1 bytes of the body, which an
// io.LimitReader guarantees, of the 64 MiB the service offers, and fails.
// What is measured is what the client read, not whether a write of the
// service failed, which depends on the operating system.
func TestRemoteServiceStopsReadingAtTheLimit(t *testing.T) {
	const (
		chunks = 1024      // of 64 KiB: 64 MiB in all
		limit  = 1 << 10   // what call may keep
		bound  = limit + 1 // what call may read: the limit and one byte to see it is passed
	)
	stop := make(chan struct{})
	handled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handled)
		rc := http.NewResponseController(w)
		chunk := make([]byte, 64<<10)
		for range chunks {
			select {
			case <-stop:
				return
			case <-r.Context().Done():
				return
			default:
			}
			// A write the client no longer reads returns at the deadline.
			if err := rc.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				return
			}
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	release := sync.OnceFunc(func() { close(stop) })
	defer srv.Close()
	defer release() // before Close, which waits for the handler

	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	var read atomic.Int64
	s := newRemoteService("service", 10*time.Second)
	s.client.Transport = countingTransport{transport, &read}
	s.limit = limit
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.call(req); err == nil || !strings.Contains(err.Error(), "larger than 1024 bytes") {
		t.Fatalf("err = %v, want larger than 1024 bytes", err)
	}
	// It reads more than the limit, to see the answer is too large, and stops there.
	if n := read.Load(); n <= limit || n > bound {
		t.Errorf("call read %d bytes of the answer, want more than %d and at most %d: it must stop at the limit", n, limit, bound)
	}
	release()
	select {
	case <-handled:
	case <-time.After(10 * time.Second):
		t.Fatal("the service's handler did not end within 10s after the client stopped reading")
	}
}

// countingTransport counts in n the bytes read from the bodies of the
// answers of rt.
type countingTransport struct {
	rt http.RoundTripper
	n  *atomic.Int64
}

func (c countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := c.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	res.Body = countingBody{res.Body, c.n}
	return res, nil
}

type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

func TestNewRemoteServiceReadsAtMostTheSharedCap(t *testing.T) {
	s := newRemoteService("service", time.Minute)
	if s.limit != maxServiceAnswer || s.client.Timeout != time.Minute {
		t.Errorf("service = limit %d, timeout %s; want %d, 1m", s.limit, s.client.Timeout, maxServiceAnswer)
	}
}
