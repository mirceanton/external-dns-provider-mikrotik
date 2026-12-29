package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"sigs.k8s.io/external-dns/endpoint"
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

// failingProvider returns err from every operation
type failingProvider struct {
	provider.Provider
	err error
}

func (p *failingProvider) Records(context.Context) ([]*endpoint.Endpoint, error) {
	return nil, p.err
}

func (p *failingProvider) ApplyChanges(context.Context, *plan.Changes) error {
	return p.err
}

func (p *failingProvider) AdjustEndpoints([]*endpoint.Endpoint) ([]*endpoint.Endpoint, error) {
	return nil, p.err
}

func (p *failingProvider) GetDomainFilter() endpoint.DomainFilterInterface {
	return &failingDomainFilter{err: p.err}
}

// failingDomainFilter cannot be serialized to JSON
type failingDomainFilter struct {
	endpoint.DomainFilterInterface
	err error
}

func (f *failingDomainFilter) MarshalJSON() ([]byte, error) {
	return nil, f.err
}

func TestProviderErrorsAreLoggedAndReturned(t *testing.T) {
	const errMsg = "unsupported DNS type: PTR"
	webhook := New(&failingProvider{err: errors.New(errMsg)})

	tests := []struct {
		name    string
		handler http.HandlerFunc
		method  string
		path    string
		body    string
	}{
		{name: "Negotiate", handler: webhook.Negotiate, method: http.MethodGet, path: "/"},
		{name: "Records", handler: webhook.Records, method: http.MethodGet, path: "/records"},
		{name: "ApplyChanges", handler: webhook.ApplyChanges, method: http.MethodPost, path: "/records", body: "{}"},
		{name: "AdjustEndpoints", handler: webhook.AdjustEndpoints, method: http.MethodPost, path: "/adjustendpoints", body: "[]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
			defer log.StandardLogger().ReplaceHooks(originalHooks)
			hook := logtest.NewGlobal()

			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set(contentTypeHeader, string(mediaTypeVersion1))
			req.Header.Set(acceptHeader, string(mediaTypeVersion1))
			rec := httptest.NewRecorder()
			tt.handler(rec, req)

			if rec.Code != http.StatusInternalServerError {
				t.Errorf("Expected status %d, got %d", http.StatusInternalServerError, rec.Code)
			}
			if got := rec.Header().Get(contentTypeHeader); got != contentTypePlaintext {
				t.Errorf("Expected content type %q, got %q", contentTypePlaintext, got)
			}
			if !strings.Contains(rec.Body.String(), errMsg) {
				t.Errorf("Expected response body to contain %q, got %q", errMsg, rec.Body.String())
			}

			var errorEntries []*log.Entry
			for _, entry := range hook.AllEntries() {
				if entry.Level == log.ErrorLevel {
					errorEntries = append(errorEntries, entry)
				}
			}
			if len(errorEntries) != 1 {
				t.Fatalf("Expected exactly 1 error log entry, got %d", len(errorEntries))
			}
			fields := errorEntries[0].Data
			if err, ok := fields[logFieldError].(error); !ok || !strings.Contains(err.Error(), errMsg) {
				t.Errorf("Expected logged error to contain %q, got %v", errMsg, fields[logFieldError])
			}
			if fields[logFieldRequestMethod] != tt.method || fields[logFieldRequestPath] != tt.path {
				t.Errorf("Expected request context %s %s, got %v %v", tt.method, tt.path, fields[logFieldRequestMethod], fields[logFieldRequestPath])
			}
		})
	}
}
