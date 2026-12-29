package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/external-dns/plan"
	"sigs.k8s.io/external-dns/provider"
)

// blockingProvider blocks in ApplyChanges until its context is cancelled
type blockingProvider struct {
	provider.Provider
	started   chan struct{}
	cancelled chan struct{}
}

func (p *blockingProvider) ApplyChanges(ctx context.Context, _ *plan.Changes) error {
	close(p.started)
	<-ctx.Done()
	close(p.cancelled)
	return ctx.Err()
}

func TestApplyChanges_ClientDisconnectCancelsContext(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "small body", body: "{}\n"},
		// The JSON decoder reads 512 bytes at first, so it never sees the trailing newline here.
		// net/http only detects disconnects once the request body has been read completely.
		{name: "body with data left after the JSON value", body: "{" + strings.Repeat(" ", 510) + "}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &blockingProvider{started: make(chan struct{}), cancelled: make(chan struct{})}
			server := httptest.NewServer(http.HandlerFunc(New(p).ApplyChanges))
			// Not server.Close(), which would block forever on a handler that is never cancelled
			defer server.CloseClientConnections()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(tt.body))
			if err != nil {
				t.Fatalf("Failed to create request: %v", err)
			}
			req.Header.Set(contentTypeHeader, string(mediaTypeVersion1))

			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err == nil {
					_ = resp.Body.Close()
				}
			}()

			select {
			case <-p.started:
			case <-time.After(5 * time.Second):
				t.Fatal("ApplyChanges was never called")
			}
			cancel()

			select {
			case <-p.cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("context was not cancelled after the client disconnected")
			}
		})
	}
}
