package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// maxServiceAnswer is the most the CLI reads of an answer of a service; a
// larger answer is an error, not a cut-off report.
const maxServiceAnswer = 64 << 20

// remoteService calls a foreground service (dif run) over its monitoring
// listener. Every call is bounded, the answer included.
type remoteService struct {
	address string       // as the user gave it, for the errors
	client  *http.Client // its Timeout bounds every call
	limit   int64        // the most of an answer that is read
}

// newRemoteService returns the service at address, whose calls may take at
// most timeout each.
func newRemoteService(address string, timeout time.Duration) remoteService {
	return remoteService{address: address, client: &http.Client{Timeout: timeout}, limit: maxServiceAnswer}
}

// call sends req and returns the answer with its body, read whole. Its errors
// say what failed and never contain the answer.
func (s remoteService) call(req *http.Request) (*http.Response, []byte, error) {
	res, err := s.client.Do(req)
	if err != nil {
		if isTimeout(err) {
			return nil, nil, fmt.Errorf("the service at %s did not answer within %s: %w", s.address, s.client.Timeout, context.DeadlineExceeded)
		}
		return nil, nil, fmt.Errorf("the service at %s cannot be reached: %w", s.address, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, s.limit+1))
	switch {
	case err != nil && isTimeout(err):
		return nil, nil, fmt.Errorf("the answer of the service at %s did not arrive within %s: %w", s.address, s.client.Timeout, context.DeadlineExceeded)
	case err != nil:
		return nil, nil, fmt.Errorf("the answer of the service at %s: %w", s.address, err)
	case int64(len(data)) > s.limit:
		return nil, nil, fmt.Errorf("the answer of the service at %s is larger than %d bytes", s.address, s.limit)
	}
	return res, data, nil
}

// isTimeout reports whether err is a timeout of a call.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}
