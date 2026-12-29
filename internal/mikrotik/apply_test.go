package mikrotik

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

// fakeRouter is an in-memory RouterOS static DNS table that rejects writes to selected records
type fakeRouter struct {
	records    []DNSRecord
	failCreate []string // names of the records that cannot be created
	failDelete []string // IDs of the records that cannot be deleted
	onFailure  func()   // called when a write is rejected
}

func (f *fakeRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reject := func() {
		if f.onFailure != nil {
			f.onFailure()
		}
		w.WriteHeader(http.StatusBadRequest)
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
		record.ID = "new-" + record.Name
		f.records = append(f.records, record)
		_ = json.NewEncoder(w).Encode(record)
	case http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/rest/ip/dns/static/")
		if slices.Contains(f.failDelete, id) {
			reject()
			return
		}
		f.records = slices.DeleteFunc(f.records, func(record DNSRecord) bool { return record.ID == id })
	}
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
			expectedError: "1 of 4 changes failed: [delete A bad.com: request failed: 400 Bad Request]; " +
				"skipped: [delete TXT txt-bad.com, create TXT txt-bad.com, create A bad.com]; succeeded: []",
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
