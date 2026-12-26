package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

var relayHTTPClient = wire.RelayHTTPClient

// ErrUnfilteredListing indicates a listing whose response headers show that the suffix was lost.
var ErrUnfilteredListing = errors.New("the relay did not confirm the requested suffix")

// Call sends a request to the relay and reads at most limit bytes of the answer.
func Call(method, target string, body []byte, headers map[string]string, timeout time.Duration, limit int64) ([]byte, int, error) {
	b, status, _, err := call(context.Background(), method, target, body, headers, timeout, limit, "")
	return b, status, err
}

// ProbeListing reads the filtered route for a diagnostic. When the suffix is refused, it
// checks the headers of the fallback route and reports its status separately.
func ProbeListing(ctx context.Context, endpoint, id string, timeout time.Duration, limit int64) ([]byte, int, int, error) {
	deadline := time.Now().Add(timeout)
	target := endpoint + ListingPath(id)
	b, status, _, err := call(ctx, "GET", target, nil, Headers(endpoint), timeout, limit, "__"+id)
	if err != nil && !errors.Is(err, ErrUnfilteredListing) {
		err = transportError("relay transport failed", target, status, err)
	}
	if err != nil || !ListingSuffixRefused(status) || !time.Now().Before(deadline) {
		return b, status, 0, err
	}
	target = endpoint + "/list"
	_, fallback, _, err := call(ctx, http.MethodHead, target, nil, Headers(endpoint), time.Until(deadline), limit, "")
	if err != nil {
		err = transportError("relay transport failed", target, fallback, err)
	}
	return nil, status, fallback, err
}

func call(ctx context.Context, method, target string, body []byte, headers map[string]string, timeout time.Duration, limit int64, probeSuffix string) ([]byte, int, http.Header, error) {
	start := time.Now()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	r, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, 0, nil, err
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	if body != nil && r.Header.Get("Content-Type") == "" {
		r.Header.Set("Content-Type", "application/json")
	}
	// HTTP/2 can return context.Canceled even when our timer expired.
	readError := func(err error) error {
		if err != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			return fmt.Errorf("read stopped after %s: %w", time.Since(start).Round(time.Millisecond), context.DeadlineExceeded)
		}
		return err
	}
	response, err := relayHTTPClient().Do(r)
	if err != nil {
		return nil, 0, nil, readError(err)
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status >= 300 && status < 400 && status != http.StatusNotModified {
		return nil, status, response.Header, fmt.Errorf("%w: HTTP %d", wire.ErrRedirect, status)
	}
	if method == http.MethodHead {
		return nil, status, response.Header, nil
	}
	if probeSuffix != "" {
		if status != http.StatusOK {
			return nil, status, response.Header, nil
		}
		// The relay echoes the applied filter on a tagged listing (cmd/dendra-relay/server.go::doGet).
		echo := response.Header.Get("X-Dendra-List-Suffix")
		if echo != probeSuffix && (echo != "" || response.Header.Get("ETag") != "") {
			return nil, status, response.Header, ErrUnfilteredListing
		}
	}
	if limit <= 0 || limit > wire.MaxHTTPBody {
		limit = wire.MaxHTTPBody
	}
	size := response.ContentLength
	if size > limit {
		return nil, status, response.Header, fmt.Errorf("%w (announced %d bytes, limit %d)", wire.ErrBodyBound, size, limit)
	}
	// Allow time for the advertised bytes at 20 KiB/s, with a two-minute total ceiling.
	// A response with no declared length keeps the original timer.
	const rate = 20 << 10
	if size > 0 {
		budget := max(timeout, min(2*time.Minute, timeout+time.Duration(size)*time.Second/rate))
		if budget > timeout && timer.Stop() {
			timer.Reset(time.Until(start.Add(budget)))
		}
	}
	b, err := wire.ReadBounded(response.Body, limit)
	return b, status, response.Header, readError(err)
}
