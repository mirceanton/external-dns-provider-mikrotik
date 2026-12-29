// Rest API Docs: https://help.mikrotik.com/docs/display/ROS/REST+API

package mikrotik

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"slices"
	"strings"

	log "github.com/sirupsen/logrus"
	"golang.org/x/net/publicsuffix"
	"sigs.k8s.io/external-dns/endpoint"
)

type MikrotikDefaults struct {
	DefaultTTL     int64  `env:"MIKROTIK_DEFAULT_TTL" envDefault:"3600"`
	DefaultComment string `env:"MIKROTIK_DEFAULT_COMMENT" envDefault:""`
}

// MikrotikConnectionConfig holds the connection details for the API client
type MikrotikConnectionConfig struct {
	BaseUrl       string `env:"MIKROTIK_BASEURL,notEmpty"`
	Username      string `env:"MIKROTIK_USERNAME,notEmpty"`
	Password      string `env:"MIKROTIK_PASSWORD,notEmpty"`
	SkipTLSVerify bool   `env:"MIKROTIK_SKIP_TLS_VERIFY" envDefault:"false"`
	CACert        string `env:"MIKROTIK_CA_CERT"`
}

// MikrotikApiClient encapsulates the client configuration and HTTP client
type MikrotikApiClient struct {
	*MikrotikDefaults
	*MikrotikConnectionConfig
	*http.Client
}

// MikrotikSystemInfo represents MikroTik system information
// https://help.mikrotik.com/docs/display/ROS/Resource
type MikrotikSystemInfo struct {
	ArchitectureName     string `json:"architecture-name"`
	BadBlocks            string `json:"bad-blocks"`
	BoardName            string `json:"board-name"`
	BuildTime            string `json:"build-time"`
	CPU                  string `json:"cpu"`
	CPUCount             string `json:"cpu-count"`
	CPUFrequency         string `json:"cpu-frequency"`
	CPULoad              string `json:"cpu-load"`
	FactorySoftware      string `json:"factory-software"`
	FreeHDDSpace         string `json:"free-hdd-space"`
	FreeMemory           string `json:"free-memory"`
	Platform             string `json:"platform"`
	TotalHDDSpace        string `json:"total-hdd-space"`
	TotalMemory          string `json:"total-memory"`
	Uptime               string `json:"uptime"`
	Version              string `json:"version"`
	WriteSectSinceReboot string `json:"write-sect-since-reboot"`
	WriteSectTotal       string `json:"write-sect-total"`
}

// apiError is returned when the RouterOS API answers with a non-2xx status
type apiError struct {
	Status string
	Body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("request failed: %s", e.Status)
}

// isAlreadyExistsError tells whether RouterOS rejected a create because of a duplicate entry.
// There is no dedicated status code for it, only a generic 400 with this detail:
// {"detail":"failure: entry already exists","error":400,"message":"Bad Request"}
func isAlreadyExistsError(err error) bool {
	var apiErr *apiError
	return errors.As(err, &apiErr) && strings.Contains(apiErr.Body, "already exists")
}

// NewMikrotikClient creates a new instance of MikrotikApiClient
func NewMikrotikClient(config *MikrotikConnectionConfig, defaults *MikrotikDefaults) (*MikrotikApiClient, error) {
	log.Infof("creating a new Mikrotik API Client")

	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		log.Errorf("failed to create cookie jar: %v", err)
		return nil, err
	}

	tlsConfig := &tls.Config{
		InsecureSkipVerify: config.SkipTLSVerify,
	}

	if config.CACert != "" {
		caCert, err := os.ReadFile(config.CACert)
		if err != nil {
			log.Errorf("failed to read CA cert: %v", err)
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to append CA cert")
		}
		tlsConfig.RootCAs = pool
	}

	client := &MikrotikApiClient{
		MikrotikDefaults:         defaults,
		MikrotikConnectionConfig: config,
		Client: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: tlsConfig,
			},
			Jar: jar,
		},
	}

	return client, nil
}

// GetSystemInfo fetches system information from the MikroTik API
func (c *MikrotikApiClient) GetSystemInfo(ctx context.Context) (*MikrotikSystemInfo, error) {
	log.Debugf("fetching system information.")

	// Send the request
	resp, err := c.doRequest(ctx, http.MethodGet, "system/resource", "", nil)
	if err != nil {
		log.Errorf("error fetching system info: %v", err)
		return nil, err
	}
	defer resp.Body.Close()

	// Parse the response
	var info MikrotikSystemInfo
	if err = json.NewDecoder(resp.Body).Decode(&info); err != nil {
		log.Errorf("error decoding response body: %v", err)
		return nil, err
	}
	log.Debugf("got system info: %+v", info)

	return &info, nil
}

// GetDNSRecordsByName fetches DNS records filtered by name and type from the MikroTik API
func (c *MikrotikApiClient) GetDNSRecords(ctx context.Context, filter DNSRecordFilter) ([]DNSRecord, error) {
	log.Debugf("fetching DNS records matching Name='%s' and Type='%s'", filter.Name, filter.Type)

	// Send the request
	resp, err := c.doRequest(ctx, http.MethodGet, "ip/dns/static", filter.toQueryParams(), nil)
	if err != nil {
		log.Errorf("error fetching DNS records: %v", err)
		return nil, err
	}
	defer resp.Body.Close()

	// Parse the response
	var records []DNSRecord
	if err = json.NewDecoder(resp.Body).Decode(&records); err != nil {
		log.Errorf("error decoding response body: %v", err)
		return nil, err
	}

	log.Debugf("fetched %d DNS records using server-side filtering", len(records))
	return records, nil
}

// DeleteRecordsFromEndpoint deletes all DNS records associated with an endpoint
func (c *MikrotikApiClient) DeleteRecordsFromEndpoint(ctx context.Context, ep *endpoint.Endpoint) error {
	log.Infof("deleting DNS records for endpoint: %+v", ep)

	if len(ep.Targets) == 0 {
		log.Warnf("no targets specified for endpoint %s, nothing to delete", ep.DNSName)
		return nil
	}

	// Find records that match this endpoint
	allRecords, err := c.GetDNSRecords(ctx, DNSRecordFilter{Name: ep.DNSName, Type: ep.RecordType})
	if err != nil {
		return fmt.Errorf("failed to get DNS records for %s::%s: %w", ep.RecordType, ep.DNSName, err)
	}

	// Match records to delete based on targets
	// TODO: maybe we can do this filtering server-side?
	for _, record := range allRecords {
		log.Debugf("Checking record: %+v", record)

		recordTarget, err := record.toExternalDNSTarget()
		if err != nil {
			log.Errorf("error converting record to external-dns target: %v", err)
			continue
		}

		if slices.Contains(ep.Targets, recordTarget) {
			// TODO: Consider also matching by TTL and providerSpecific if provided in the endpoint
			err := c.deleteDNSRecord(ctx, &record)
			if err != nil {
				log.Errorf("error deleting DNS record %s: %v", record.ID, err)
				return err
			}
		}
	}

	return nil
}

// CreateRecordsFromEndpoint creates multiple DNS records in batch
func (c *MikrotikApiClient) CreateRecordsFromEndpoint(ctx context.Context, ep *endpoint.Endpoint) ([]*DNSRecord, error) {
	log.Infof("creating DNS records for endpoint: %+v", ep)

	if len(ep.Targets) == 0 {
		log.Warnf("no targets specified for endpoint %s, nothing to delete", ep.DNSName)
		return nil, nil
	}

	// Convert endpoint to multiple DNS records
	records, err := NewDNSRecords(ep)
	if err != nil {
		return nil, fmt.Errorf("failed to convert endpoint to DNS records: %w", err)
	}

	createdRecords := []*DNSRecord{}
	for _, record := range records {
		created, err := c.ensureDNSRecord(ctx, record)
		if err != nil {
			return nil, fmt.Errorf("failed to create DNS record: %w", err)
		}
		createdRecords = append(createdRecords, created)
	}

	log.Infof("successfully created %d DNS records", len(createdRecords))
	return createdRecords, nil
}

// UpdateRecordFromEndpoint turns the DNS record of an endpoint with a single target into that of another one.
// The record is changed in place, so there is no point in time at which it does not exist.
//
// Creating the new record before deleting the old one is not an option: RouterOS allows multiple records
// with the same name and different targets, but not ones that only differ in settings like the TTL or comment.
func (c *MikrotikApiClient) UpdateRecordFromEndpoint(ctx context.Context, oldEndpoint, newEndpoint *endpoint.Endpoint) error {
	log.Infof("updating DNS record from endpoint %+v to %+v", oldEndpoint, newEndpoint)

	desiredRecords, err := NewDNSRecords(newEndpoint)
	if err != nil {
		return fmt.Errorf("failed to convert endpoint to DNS records: %w", err)
	}
	if len(desiredRecords) != 1 {
		return fmt.Errorf("expected a single target, got %d", len(desiredRecords))
	}
	desired := desiredRecords[0]
	c.applyDefaults(desired)

	allRecords, err := c.GetDNSRecords(ctx, DNSRecordFilter{Name: oldEndpoint.DNSName, Type: oldEndpoint.RecordType})
	if err != nil {
		return fmt.Errorf("failed to get DNS records for %s::%s: %w", oldEndpoint.RecordType, oldEndpoint.DNSName, err)
	}

	// The record to keep is the one that already is as desired, if any, or else the first old one
	var oldRecords []DNSRecord
	var kept *DNSRecord
	for i := range allRecords {
		record := &allRecords[i]
		if record.isEquivalentTo(desired) {
			kept = record
		}
		target, err := record.toExternalDNSTarget()
		if err != nil {
			log.Errorf("error converting record to external-dns target: %v", err)
			continue
		}
		if slices.Contains(oldEndpoint.Targets, target) {
			oldRecords = append(oldRecords, *record)
		}
	}
	if kept == nil {
		if len(oldRecords) == 0 {
			log.Warnf("DNS record %s::%s to update not found, creating it", oldEndpoint.RecordType, oldEndpoint.DNSName)
			_, err := c.ensureDNSRecord(ctx, desired)
			return err
		}
		kept = &oldRecords[0]
	}

	// Any other old records are redundant, and could conflict with the update
	for i := range oldRecords {
		if oldRecords[i].ID != kept.ID {
			if err := c.deleteDNSRecord(ctx, &oldRecords[i]); err != nil {
				return err
			}
		}
	}

	return c.updateDNSRecord(ctx, kept, desired)
}

// ensureDNSRecord creates a single DNS record, unless an identical one is already there.
// This happens when retrying a batch that was only partially applied.
// The lookup is only done on conflict, so regular creates still cost a single request.
//
// An existing record that differs from the desired one is reported and left untouched, since
// it may have been created by someone else: not all external-dns registries can tell us that.
func (c *MikrotikApiClient) ensureDNSRecord(ctx context.Context, record *DNSRecord) (*DNSRecord, error) {
	// The defaults have to be part of the comparison below
	c.applyDefaults(record)

	created, createErr := c.createDNSRecord(ctx, record)
	if createErr == nil || !isAlreadyExistsError(createErr) {
		return created, createErr
	}
	log.Infof("DNS record %s::%s already exists, comparing it to the desired state", record.Type, record.Name)

	existingRecords, err := c.GetDNSRecords(ctx, DNSRecordFilter{Name: record.Name, Type: record.Type})
	if err != nil {
		return nil, fmt.Errorf("failed to look up existing DNS record: %w", err)
	}
	for i := range existingRecords {
		if existingRecords[i].isEquivalentTo(record) {
			log.Infof("DNS record %s is already up to date", existingRecords[i].ID)
			return &existingRecords[i], nil
		}
	}

	return nil, fmt.Errorf("a conflicting %s record for %s exists with different settings: %w", record.Type, record.Name, createErr)
}

// applyDefaults fills in the default TTL and comment on records that don't specify them
func (c *MikrotikApiClient) applyDefaults(record *DNSRecord) {
	// Enforce Default TTL
	if record.TTL == "0s" && c.DefaultTTL > 0 {
		log.Debugf("Setting default TTL for created record: %+v", record)
		record.TTL, _ = EndpointTTLtoMikrotikTTL(endpoint.TTL(c.DefaultTTL))
	}

	// Enforce Default Comment
	if c.DefaultComment != "" {
		if record.Comment != "" {
			log.Debugf("Record already has a comment, skipping default comment: %+v", record)
		} else {
			log.Debugf("Setting default comment for created record: %+v", record)
			record.Comment = c.DefaultComment
		}
	}
}

// createDNSRecord creates a single DNS record
func (c *MikrotikApiClient) createDNSRecord(ctx context.Context, record *DNSRecord) (*DNSRecord, error) {
	log.Infof("creating DNS record: %+v", record)

	// Serialize the data to JSON to be sent to the API
	jsonBody, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("error marshalling DNS record: %w", err)
	}

	// Send the request
	resp, err := c.doRequest(ctx, http.MethodPut, "ip/dns/static", "", bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("error creating DNS record: %w", err)
	}
	defer resp.Body.Close()

	// Parse the response
	var createdRecord DNSRecord
	if err = json.NewDecoder(resp.Body).Decode(&createdRecord); err != nil {
		return nil, fmt.Errorf("error decoding response body for record: %w", err)
	}
	log.Debugf("created record: %+v", createdRecord)

	return &createdRecord, nil
}

// updateDNSRecord changes the fields of an existing DNS record that differ from the desired ones
func (c *MikrotikApiClient) updateDNSRecord(ctx context.Context, existing, desired *DNSRecord) error {
	fields, err := existing.changedFields(desired)
	if err != nil {
		return fmt.Errorf("error comparing DNS records: %w", err)
	}
	if len(fields) == 0 {
		log.Infof("DNS record %s is already up to date", existing.ID)
		return nil
	}
	log.Infof("updating DNS record (ID: %s): %v", existing.ID, fields)

	jsonBody, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("error marshalling DNS record fields: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPatch, fmt.Sprintf("ip/dns/static/%s", existing.ID), "", bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("error updating DNS record: %w", err)
	}
	defer resp.Body.Close()
	log.Debugf("record updated successfully: %s", existing.ID)

	return nil
}

// deleteDNSRecord deletes a single DNS record
func (c *MikrotikApiClient) deleteDNSRecord(ctx context.Context, record *DNSRecord) error {
	log.Infof("deleting DNS record (ID: %s)", record.ID)

	resp, err := c.doRequest(ctx, http.MethodDelete, fmt.Sprintf("ip/dns/static/%s", record.ID), "", nil)
	if err != nil {
		log.Errorf("error deleting DNS record %s: %v", record.ID, err)
		return err
	}
	defer resp.Body.Close()
	log.Debugf("record deleted successfully: %s", record.ID)

	return nil
}

// doRequest sends an HTTP request to the MikroTik API with credentials
// queryString will be appended to the path as-is (should already be encoded)
// The request is aborted as soon as ctx is cancelled or its deadline expires.
func (c *MikrotikApiClient) doRequest(ctx context.Context, method, path string, queryString string, body io.Reader) (*http.Response, error) {
	// Build URL with query parameters
	baseURL := fmt.Sprintf("%s/rest/%s", c.BaseUrl, path)

	// Add query parameters if provided
	if queryString != "" {
		baseURL += "?" + queryString
	}

	log.Debugf("sending %s request to: %s", method, baseURL)

	req, err := http.NewRequestWithContext(ctx, method, baseURL, body)
	if err != nil {
		log.Errorf("failed to create HTTP request: %v", err)
		return nil, err
	}

	req.SetBasicAuth(c.Username, c.Password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.Do(req)
	if err != nil {
		log.Errorf("error sending HTTP request: %v", err)
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		log.Errorf("request failed with status %s, response: %s", resp.Status, string(respBody))
		return nil, &apiError{Status: resp.Status, Body: string(respBody)}
	}
	log.Debugf("request succeeded with status %s", resp.Status)

	return resp, nil
}
