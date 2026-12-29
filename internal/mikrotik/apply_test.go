package mikrotik

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

// fakeRouter is an in-memory RouterOS static DNS table that rejects writes to selected records
type fakeRouter struct {
	mu         sync.Mutex // held while serving a request, which can outlive the client's call if that is cancelled
	records    []DNSRecord
	failCreate []string // names of the records that cannot be created
	failDelete []string // IDs of the records that cannot be deleted
	onFailure  func()   // called when a write is rejected

	// intercept is called before each request, and rejects it by returning true
	intercept func(r *http.Request) bool
}

func (f *fakeRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	reject := func() {
		if f.onFailure != nil {
			f.onFailure()
		}
		w.WriteHeader(http.StatusBadRequest)
	}
	rejectDuplicate := func() {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail":"failure: entry already exists","error":400,"message":"Bad Request"}`))
	}
	if f.intercept != nil && f.intercept(r) {
		reject()
		return
	}

	switch r.Method {
	case http.MethodGet:
		matching := []DNSRecord{}
		for _, record := range f.records {
			if record.Name == r.URL.Query().Get("name") && strings.Contains(r.URL.Query().Get("type"), record.Type) {
				matching = append(matching, record)
			}
		}
		_ = json.NewEncoder(w).Encode(matching)
	case http.MethodPut:
		var record DNSRecord
		_ = json.NewDecoder(r.Body).Decode(&record)
		if slices.Contains(f.failCreate, record.Name) {
			reject()
			return
		}
		if f.conflicts(record) {
			rejectDuplicate()
			return
		}
		record.ID = "new-" + record.Name
		f.records = append(f.records, record)
		_ = json.NewEncoder(w).Encode(record)
	case http.MethodPatch:
		id := strings.TrimPrefix(r.URL.Path, "/rest/ip/dns/static/")
		i := slices.IndexFunc(f.records, func(record DNSRecord) bool { return record.ID == id })
		if i < 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		updated := f.records[i]
		_ = json.NewDecoder(r.Body).Decode(&updated) // only overwrites the fields in the request
		if f.conflicts(updated) {
			rejectDuplicate()
			return
		}
		f.records[i] = updated
		_ = json.NewEncoder(w).Encode(updated)
	case http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/rest/ip/dns/static/")
		if slices.Contains(f.failDelete, id) {
			reject()
			return
		}
		f.records = slices.DeleteFunc(f.records, func(record DNSRecord) bool { return record.ID == id })
	}
}

// conflicts tells whether RouterOS rejects a record because of another one. Of the records with the same
// name, type and target, it allows one that is enabled and one that is disabled. Other settings don't matter.
func (f *fakeRouter) conflicts(record DNSRecord) bool {
	key := func(r DNSRecord) DNSRecord {
		return DNSRecord{Name: r.Name, Type: r.Type, Address: r.Address, Text: r.Text, Disabled: strconv.FormatBool(r.Disabled == "true")}
	}
	return slices.ContainsFunc(f.records, func(other DNSRecord) bool {
		return other.ID != record.ID && key(other) == key(record)
	})
}

// ids returns the sorted IDs of the records on the router
func (f *fakeRouter) ids() []string {
	ids := []string{}
	for _, record := range f.records {
		ids = append(ids, record.ID)
	}
	slices.Sort(ids)
	return ids
}

func (f *fakeRouter) newProvider(t *testing.T) *MikrotikProvider {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)

	client, err := NewMikrotikClient(&MikrotikConnectionConfig{BaseUrl: server.URL}, &MikrotikDefaults{})
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	return &MikrotikProvider{client: client}
}

func TestMikrotikProvider_ApplyChanges_ContinuesPastFailures(t *testing.T) {
	a := func(name, target string) *endpoint.Endpoint {
		return NewEndpoint(name, []string{target}, "A", 0, nil)
	}
	ownership := func(ownedRecord, text string) *endpoint.Endpoint {
		return NewEndpoint("txt-"+ownedRecord, []string{text}, "TXT", 0, nil).
			WithLabel(endpoint.OwnedRecordLabelKey, ownedRecord)
	}
	aRecord := func(id, name string) DNSRecord {
		return DNSRecord{ID: id, Name: name, Type: "A", Address: "1.1.1.1", TTL: "1h"}
	}
	txtRecord := func(id, ownedRecord string) DNSRecord {
		return DNSRecord{ID: id, Name: "txt-" + ownedRecord, Type: "TXT", Text: "old", TTL: "1h"}
	}

	tests := []struct {
		name          string
		router        *fakeRouter
		changes       *plan.Changes
		expectedIDs   []string
		expectedError string
	}{
		{
			name:   "a failed create does not block unrelated creates",
			router: &fakeRouter{failCreate: []string{"bad.com"}},
			changes: &plan.Changes{
				Create: []*endpoint.Endpoint{a("one.com", "1.1.1.1"), a("bad.com", "1.1.1.1"), a("two.com", "1.1.1.1")},
			},
			expectedIDs: []string{"new-one.com", "new-two.com"},
			expectedError: "1 of 3 changes failed: [create A bad.com: failed to create DNS record: error creating DNS record: request failed: 400 Bad Request]; " +
				"skipped: []; succeeded: [create A one.com, create A two.com]",
		},
		{
			name:   "an endpoint that cannot be converted does not block unrelated creates",
			router: &fakeRouter{},
			changes: &plan.Changes{
				Create: []*endpoint.Endpoint{a("bad.com", "not-an-ip"), a("one.com", "1.1.1.1")},
			},
			expectedIDs:   []string{"new-one.com"},
			expectedError: "1 of 2 changes failed: [create A bad.com: failed to convert endpoint to DNS records: ",
		},
		{
			name:   "a failed create does not block another record type of the same name",
			router: &fakeRouter{},
			changes: &plan.Changes{
				Create: []*endpoint.Endpoint{a("dual.com", "not-an-ip"), NewEndpoint("dual.com", []string{"::1"}, "AAAA", 0, nil)},
			},
			expectedIDs:   []string{"new-dual.com"},
			expectedError: "skipped: []; succeeded: [create AAAA dual.com]",
		},
		{
			name: "a failed delete does not block unrelated deletes and creates",
			router: &fakeRouter{
				records:    []DNSRecord{aRecord("bad", "bad.com"), aRecord("gone", "gone.com")},
				failDelete: []string{"bad"},
			},
			changes: &plan.Changes{
				Delete: []*endpoint.Endpoint{a("bad.com", "1.1.1.1"), a("gone.com", "1.1.1.1")},
				Create: []*endpoint.Endpoint{a("one.com", "1.1.1.1")},
			},
			expectedIDs: []string{"bad", "new-one.com"},
			expectedError: "1 of 3 changes failed: [delete A bad.com: request failed: 400 Bad Request]; " +
				"skipped: []; succeeded: [delete A gone.com, create A one.com]",
		},
		{
			name: "a record that cannot be deleted keeps its ownership record",
			router: &fakeRouter{
				records:    []DNSRecord{aRecord("bad", "bad.com"), txtRecord("bad-txt", "bad.com"), aRecord("gone", "gone.com"), txtRecord("gone-txt", "gone.com")},
				failDelete: []string{"bad"},
			},
			changes: &plan.Changes{
				Delete: []*endpoint.Endpoint{ownership("bad.com", "old"), a("bad.com", "1.1.1.1"), a("gone.com", "1.1.1.1"), ownership("gone.com", "old")},
			},
			expectedIDs: []string{"bad", "bad-txt"},
			expectedError: "1 of 4 changes failed: [delete A bad.com: request failed: 400 Bad Request]; " +
				"skipped: [delete TXT txt-bad.com]; succeeded: [delete A gone.com, delete TXT txt-gone.com]",
		},
		{
			name: "an update whose delete failed is not half applied",
			router: &fakeRouter{
				records:    []DNSRecord{aRecord("bad", "bad.com"), txtRecord("bad-txt", "bad.com")},
				failDelete: []string{"bad"},
			},
			changes: &plan.Changes{
				UpdateOld: []*endpoint.Endpoint{a("bad.com", "1.1.1.1"), ownership("bad.com", "old")},
				UpdateNew: []*endpoint.Endpoint{a("bad.com", "2.2.2.2"), ownership("bad.com", "new")},
			},
			expectedIDs: []string{"bad", "bad-txt"},
			expectedError: "1 of 3 changes failed: [delete A bad.com: request failed: 400 Bad Request]; " +
				"skipped: [update TXT txt-bad.com, create A bad.com]; succeeded: []",
		},
		{
			name:   "a record is not created without its ownership record",
			router: &fakeRouter{failCreate: []string{"txt-bad.com"}},
			changes: &plan.Changes{
				Create: []*endpoint.Endpoint{a("bad.com", "1.1.1.1"), a("one.com", "1.1.1.1"), ownership("bad.com", "new"), ownership("one.com", "new")},
			},
			expectedIDs: []string{"new-one.com", "new-txt-one.com"},
			expectedError: "1 of 4 changes failed: [create TXT txt-bad.com: failed to create DNS record: error creating DNS record: request failed: 400 Bad Request]; " +
				"skipped: [create A bad.com]; succeeded: [create TXT txt-one.com, create A one.com]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.router.newProvider(t).ApplyChanges(t.Context(), tt.changes)

			if got := tt.router.ids(); !slices.Equal(got, tt.expectedIDs) {
				t.Errorf("Expected records %v on the router, got %v", tt.expectedIDs, got)
			}
			if err == nil {
				t.Fatal("Expected an error, got none")
			}
			if !strings.Contains(err.Error(), tt.expectedError) {
				t.Errorf("Expected error to contain:\n%s\ngot:\n%s", tt.expectedError, err)
			}
		})
	}
}

func TestMikrotikProvider_ApplyChanges_CancellationKeepsEarlierFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	failures := 0
	router := &fakeRouter{failCreate: []string{"r1.com", "r2.com"}}
	router.onFailure = func() {
		if failures++; failures == 2 {
			cancel()
		}
	}

	changes := &plan.Changes{}
	for i := range 5 {
		changes.Create = append(changes.Create, NewEndpoint(fmt.Sprintf("r%d.com", i), []string{"1.1.1.1"}, "A", 0, nil))
	}
	err := router.newProvider(t).ApplyChanges(ctx, changes)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("Expected context.Canceled, got %v", err)
	}
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		t.Errorf("Expected the failure before the cancellation to be reported, got %v", err)
	}
	if want := "skipped: [create A r3.com, create A r4.com]; succeeded: [create A r0.com]"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Expected error to contain %q, got %v", want, err)
	}
}

// An update that keeps the owned record in place must never leave it without an ownership record:
// not when replacing the ownership record fails, and not when the context ends along the way.
func TestMikrotikProvider_ApplyChanges_UpdateKeepsOwnership(t *testing.T) {
	endpoints := func(text, comment string, targets ...string) []*endpoint.Endpoint {
		providerSpecific := []map[string]string{{"comment": comment}}
		return []*endpoint.Endpoint{
			NewEndpoint("x.com", targets, "A", 3600, providerSpecific),
			NewEndpoint("txt-x.com", []string{text}, "TXT", 0, providerSpecific).WithLabel(endpoint.OwnedRecordLabelKey, "x.com"),
		}
	}
	changes := map[string]*plan.Changes{
		"new text": {
			UpdateOld: endpoints("old", "c", "1.1.1.1"),
			UpdateNew: endpoints("new", "c", "1.1.1.1", "2.2.2.2"),
		},
		"new metadata": {
			UpdateOld: endpoints("old", "c", "1.1.1.1"),
			UpdateNew: endpoints("old", "d", "1.1.1.1"),
		},
	}

	for name, change := range changes {
		// Cut the batch short at every possible request, by an error or by cancellation
		for failAt := range 12 {
			for _, cancelled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/request %d/cancelled %t", name, failAt, cancelled), func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()

					router := &fakeRouter{records: []DNSRecord{
						{ID: "a", Name: "x.com", Type: "A", Address: "1.1.1.1", TTL: "1h", Comment: "c"},
						{ID: "txt", Name: "txt-x.com", Type: "TXT", Text: "old", TTL: "0s", Comment: "c"},
					}}
					has := func(recordType string) bool {
						return slices.ContainsFunc(router.records, func(r DNSRecord) bool { return r.Type == recordType })
					}

					requests := 0
					router.intercept = func(*http.Request) bool {
						if has("A") && !has("TXT") {
							t.Errorf("Ownership record missing before request %d: %+v", requests, router.records)
						}
						requests++
						if requests-1 != failAt {
							return false
						}
						if cancelled {
							cancel()
							return false
						}
						return true
					}

					err := router.newProvider(t).ApplyChanges(ctx, change)

					router.mu.Lock()
					defer router.mu.Unlock()
					if !has("TXT") && has("A") {
						t.Errorf("Ownership record missing in the end: %+v", router.records)
					}
					if failAt >= requests && err != nil {
						t.Errorf("Expected no error, got %v", err)
					}
				})
			}
		}
	}
}

func TestMikrotikApiClient_UpdateRecordFromEndpoint(t *testing.T) {
	txt := func(text string, ttl int64, props map[string]string) *endpoint.Endpoint {
		return NewEndpoint("txt-x.com", []string{text}, "TXT", ttl, []map[string]string{props})
	}
	record := func(id, text, ttl, comment, disabled string) DNSRecord {
		return DNSRecord{ID: id, Name: "txt-x.com", Type: "TXT", Text: text, TTL: ttl, Comment: comment, Disabled: disabled}
	}

	tests := []struct {
		name     string
		records  []DNSRecord
		old, new *endpoint.Endpoint
		expected []DNSRecord
	}{
		{
			name:     "changes the text and leaves records with another text alone",
			records:  []DNSRecord{record("other", "other", "1h", "", "false"), record("txt", "old", "1h", "", "false")},
			old:      txt("old", 3600, nil),
			new:      txt("new", 3600, nil),
			expected: []DNSRecord{record("other", "other", "1h", "", "false"), record("txt", "new", "1h", "", "false")},
		},
		{
			name:     "changes and clears settings",
			records:  []DNSRecord{record("txt", "old", "1h", "c", "true")},
			old:      txt("old", 3600, map[string]string{"comment": "c", "disabled": "true"}),
			new:      txt("old", 7200, nil),
			expected: []DNSRecord{record("txt", "old", "2h", "", "false")},
		},
		{
			name:     "creates a record that is gone",
			old:      txt("old", 3600, nil),
			new:      txt("new", 3600, nil),
			expected: []DNSRecord{record("new-txt-x.com", "new", "1h", "", "")},
		},
		{
			name:     "keeps a record that is already up to date and removes the old one",
			records:  []DNSRecord{record("txt", "old", "1h", "", "false"), record("up-to-date", "new", "1h", "", "false")},
			old:      txt("old", 3600, nil),
			new:      txt("new", 3600, nil),
			expected: []DNSRecord{record("up-to-date", "new", "1h", "", "false")},
		},
		{
			name:     "removes a disabled duplicate",
			records:  []DNSRecord{record("disabled", "old", "1h", "", "true"), record("enabled", "old", "1h", "", "false")},
			old:      txt("old", 3600, nil),
			new:      txt("old", 7200, nil),
			expected: []DNSRecord{record("disabled", "old", "2h", "", "false")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := &fakeRouter{records: tt.records}
			if err := router.newProvider(t).client.UpdateRecordFromEndpoint(t.Context(), tt.old, tt.new); err != nil {
				t.Fatalf("Expected no error, got %v", err)
			}
			if !slices.Equal(router.records, tt.expected) {
				t.Errorf("Expected records %+v, got %+v", tt.expected, router.records)
			}
		})
	}
}
