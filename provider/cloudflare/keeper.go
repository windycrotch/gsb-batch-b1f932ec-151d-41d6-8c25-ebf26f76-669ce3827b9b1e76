// Package cloudflare implements the Cloudflare DNS provider.
package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/database64128/ddns-go/producer"
	"github.com/database64128/ddns-go/provider"
)

// KeeperConfig contains configuration options specific to the Cloudflare domain DNS record keeper.
type KeeperConfig struct {
	// ZoneID is the ID of the Cloudflare zone.
	ZoneID string `json:"zone_id"`

	// ARecord is the configuration for the managed A record.
	ARecord RecordConfig `json:"a_record,omitzero"`

	// AAAARecord is the configuration for the managed AAAA record.
	AAAARecord RecordConfig `json:"aaaa_record,omitzero"`

	// HTTPSRecord is the configuration for the managed HTTPS record.
	HTTPSRecord RecordConfig `json:"https_record,omitzero"`
}

// RecordConfig contains configuration options for a managed DNS record.
type RecordConfig struct {
	// Enabled controls whether to manage the record.
	Enabled bool `json:"enabled"`

	// Priority is the SvcPriority of the managed HTTPS DNS record.
	//
	// Per RFC 9460:
	//
	//	When SvcPriority is 0, the SVCB record is in AliasMode (Section 2.4.2).
	//	Otherwise, it is in ServiceMode (Section 2.4.3).
	Priority uint16 `json:"priority,omitzero"`

	// Proxied controls whether to proxy the A/AAAA record through Cloudflare.
	Proxied bool `json:"proxied,omitzero"`

	// TTL is the TTL of the managed DNS record in seconds.
	// Setting to 1 means 'automatic'. Value must be between 60 and 86400,
	// with the minimum reduced to 30 for Enterprise zones.
	TTL int `json:"ttl"`

	// Target is the target of the managed HTTPS DNS record.
	// If empty, "." is used.
	Target string `json:"target,omitzero"`

	// SvcParams are additional SvcParamKey=SvcParamValue pairs for the managed HTTPS DNS record.
	// Depending on the configured sources, "ipv4hint" and/or "ipv6hint" may not be allowed in the list.
	SvcParams string `json:"svc_params,omitzero"`

	// Comment is a comment about the managed DNS record.
	Comment string `json:"comment,omitzero"`

	// Tags are custom tags for the managed DNS record.
	Tags []string `json:"tags,omitzero"`
}

// Keeper interacts with Cloudflare's API to manage a domain's DNS records.
//
// Keeper implements [provider.RecordKeeper].
type Keeper struct {
	domain string
	client *Client
	config KeeperConfig

	sourceIPv4Text []byte
	sourceIPv6Text []byte
	aRecord        DNSRecord
	aaaaRecord     DNSRecord
	httpsRecord    DNSRecord
	isFed          bool
	hasFetched     bool
	lastSyncWrites int
	dirtyA         bool
	dirtyAAAA      bool
	dirtyHTTPS     bool
}

// NewKeeper creates a new [Keeper].
func NewKeeper(domain string, client *Client, config KeeperConfig) (*Keeper, error) {
	if domain == "" {
		return nil, errors.New("domain is required")
	}
	if config.ZoneID == "" {
		return nil, errors.New("zone ID is required")
	}
	return &Keeper{
		domain: domain,
		client: client,
		config: config,
	}, nil
}

var _ provider.RecordKeeper = (*Keeper)(nil)

// FeedSourceState feeds the current IP addresses of the source to the record keeper.
//
// FeedSourceState implements [provider.RecordKeeper.FeedSourceState].
func (k *Keeper) FeedSourceState(msg producer.Message) {
	k.sourceIPv4Text = msg.IPv4.AppendTo(k.sourceIPv4Text[:0])
	k.sourceIPv6Text = msg.IPv6.AppendTo(k.sourceIPv6Text[:0])
	k.isFed = true
}

// clearFetched clears the fetched state of the managed records.
func (k *Keeper) clearFetched() {
	k.aRecord.ID = ""
	k.aaaaRecord.ID = ""
	k.httpsRecord.ID = ""
	k.hasFetched = false
}

// LastSyncWriteCount returns the number of write requests (create, update,
// delete) issued by the most recent [Keeper.SyncRecords] call.
func (k *Keeper) LastSyncWriteCount() int {
	return k.lastSyncWrites
}

// FetchRecords fetches the state of the domain's managed DNS records.
//
// FetchRecords implements [provider.RecordKeeper.FetchRecords].
func (k *Keeper) FetchRecords(ctx context.Context) error {
	k.clearFetched()
	k.lastSyncWrites = 0

	records, err := k.client.ListDNSRecords(ctx, k.config.ZoneID, &ListDNSRecordsRequest{
		Name: k.domain,
	})
	if err != nil {
		return fmt.Errorf("failed to list DNS records: %w", err)
	}

	for _, record := range records {
		switch record.Type {
		case "A":
			if k.config.ARecord.Enabled {
				if k.aRecord.ID != "" {
					return fmt.Errorf("unsupported additional A record with ID %q", record.ID)
				}
				k.aRecord = record
			}
		case "AAAA":
			if k.config.AAAARecord.Enabled {
				if k.aaaaRecord.ID != "" {
					return fmt.Errorf("unsupported additional AAAA record with ID %q", record.ID)
				}
				k.aaaaRecord = record
			}
		case "HTTPS":
			if k.config.HTTPSRecord.Enabled {
				if k.httpsRecord.ID != "" {
					return fmt.Errorf("duplicate HTTPS record with ID %q", record.ID)
				}
				k.httpsRecord = record
			}
		case "CNAME":
			return fmt.Errorf("found CNAME record with ID %q", record.ID)
		}
	}

	k.hasFetched = true
	return nil
}

// SyncRecords synchronizes the domain's managed DNS records with the source state,
// creating or updating records as needed.
//
// SyncRecords implements [provider.RecordKeeper.SyncRecords].
func (k *Keeper) SyncRecords(ctx context.Context) error {
	if !k.isFed {
		return provider.ErrKeeperFeedFirst
	}
	if !k.hasFetched {
		return provider.ErrKeeperFetchFirst
	}

	prev := k.snapshot()
	k.lastSyncWrites = 0
	k.dirtyA = false
	k.dirtyAAAA = false
	k.dirtyHTTPS = false

	// Attempt every enabled record even if an earlier one fails. Otherwise a
	// transient failure on the first record would leave the remaining records
	// stale until the next retry, which is exactly the partial-update state we
	// want to avoid lingering on.
	var errs []error
	if k.config.ARecord.Enabled {
		if err := k.syncARecord(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to sync A record: %w", err))
		}
	}
	if k.config.AAAARecord.Enabled {
		if err := k.syncAAAARecord(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to sync AAAA record: %w", err))
		}
	}
	if k.config.HTTPSRecord.Enabled {
		if err := k.syncHTTPSRecord(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to sync HTTPS record: %w", err))
		}
	}

	err := errors.Join(errs...)

	// If the caller canceled the sync, some records may already have been
	// written while others were not. Roll those writes back so the zone is
	// left in a consistent state rather than half-updated.
	if err != nil && ctx.Err() != nil && k.anyDirty() {
		if rbErr := k.rollback(ctx, prev); rbErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to roll back partial sync: %w", rbErr))
		}
	}

	return err
}

// PendingWriteCount returns the number of write requests (create, update,
// delete) that the next [Keeper.SyncRecords] call would issue, assuming a
// successful fetch and no source changes in between.
//
// It is intended for callers that want to rate-limit write traffic.
func (k *Keeper) PendingWriteCount() int {
	if !k.isFed || !k.hasFetched {
		return 0
	}
	var n int
	if k.config.ARecord.Enabled && k.needsARecordWrite() {
		n++
	}
	if k.config.AAAARecord.Enabled && k.needsAAAARecordWrite() {
		n++
	}
	if k.config.HTTPSRecord.Enabled && k.needsHTTPSRecordWrite(k.buildSvcParams()) {
		n++
	}
	return n
}

func (k *Keeper) anyDirty() bool { return k.dirtyA || k.dirtyAAAA || k.dirtyHTTPS }

// syncARecord synchronizes the managed A record with the source state.
func (k *Keeper) syncARecord(ctx context.Context) (err error) {
	if len(k.sourceIPv4Text) == 0 {
		if k.aRecord.ID == "" {
			return nil
		}
		k.lastSyncWrites++
		if err := k.client.DeleteDNSRecord(ctx, k.config.ZoneID, k.aRecord.ID); err != nil {
			return fmt.Errorf("failed to delete A record: %w", err)
		}
		k.aRecord = DNSRecord{}
		k.dirtyA = true
		return nil
	}

	if k.aRecord.ID == "" {
		k.lastSyncWrites++
		record, err := k.client.CreateDNSRecord(ctx, k.config.ZoneID, &DNSRecord{
			Name:    k.domain,
			Type:    "A",
			Content: string(k.sourceIPv4Text),
			Proxied: k.config.ARecord.Proxied,
			TTL:     k.config.ARecord.TTL,
			Comment: k.config.ARecord.Comment,
			Tags:    k.config.ARecord.Tags,
		})
		if err != nil {
			return fmt.Errorf("failed to create A record: %w", err)
		}
		k.aRecord = record
		k.dirtyA = true
		return nil
	}

	if !k.needsARecordWrite() {
		return nil
	}

	k.lastSyncWrites++
	record, err := k.client.UpdateDNSRecord(ctx, k.config.ZoneID, k.aRecord.ID, &UpdateDNSRecordRequest{
		Content: string(k.sourceIPv4Text),
		Proxied: &k.config.ARecord.Proxied,
		TTL:     k.config.ARecord.TTL,
		Comment: &k.config.ARecord.Comment,
		Tags:    k.config.ARecord.Tags,
	})
	if err != nil {
		return fmt.Errorf("failed to update A record: %w", err)
	}
	k.aRecord = record
	k.dirtyA = true

	return nil
}

// needsARecordWrite reports whether the A record differs from the desired state.
//
// The desired state is derived solely from the fed source state and the
// configuration, so a successful write always makes this return false.
//
// Future consideration: We don't know if the API guarantees the order of tags.
// Maybe we should sort the tags before comparing them.
func (k *Keeper) needsARecordWrite() bool {
	if len(k.sourceIPv4Text) == 0 {
		return k.aRecord.ID != ""
	}
	if k.aRecord.ID == "" {
		return true
	}
	return k.aRecord.Content != string(k.sourceIPv4Text) ||
		k.aRecord.Proxied != k.config.ARecord.Proxied ||
		k.aRecord.TTL != k.config.ARecord.TTL ||
		k.aRecord.Comment != k.config.ARecord.Comment ||
		!slices.Equal(k.aRecord.Tags, k.config.ARecord.Tags)
}

// syncAAAARecord synchronizes the managed AAAA record with the source state.
func (k *Keeper) syncAAAARecord(ctx context.Context) (err error) {
	if len(k.sourceIPv6Text) == 0 {
		if k.aaaaRecord.ID == "" {
			return nil
		}
		k.lastSyncWrites++
		if err := k.client.DeleteDNSRecord(ctx, k.config.ZoneID, k.aaaaRecord.ID); err != nil {
			return fmt.Errorf("failed to delete AAAA record: %w", err)
		}
		k.aaaaRecord = DNSRecord{}
		k.dirtyAAAA = true
		return nil
	}

	if k.aaaaRecord.ID == "" {
		k.lastSyncWrites++
		record, err := k.client.CreateDNSRecord(ctx, k.config.ZoneID, &DNSRecord{
			Name:    k.domain,
			Type:    "AAAA",
			Content: string(k.sourceIPv6Text),
			Proxied: k.config.AAAARecord.Proxied,
			TTL:     k.config.AAAARecord.TTL,
			Comment: k.config.AAAARecord.Comment,
			Tags:    k.config.AAAARecord.Tags,
		})
		if err != nil {
			return fmt.Errorf("failed to create AAAA record: %w", err)
		}
		k.aaaaRecord = record
		k.dirtyAAAA = true
		return nil
	}

	if !k.needsAAAARecordWrite() {
		return nil
	}

	k.lastSyncWrites++
	record, err := k.client.UpdateDNSRecord(ctx, k.config.ZoneID, k.aaaaRecord.ID, &UpdateDNSRecordRequest{
		Content: string(k.sourceIPv6Text),
		Proxied: &k.config.AAAARecord.Proxied,
		TTL:     k.config.AAAARecord.TTL,
		Comment: &k.config.AAAARecord.Comment,
		Tags:    k.config.AAAARecord.Tags,
	})
	if err != nil {
		return fmt.Errorf("failed to update AAAA record: %w", err)
	}
	k.aaaaRecord = record
	k.dirtyAAAA = true

	return nil
}

// needsAAAARecordWrite reports whether the AAAA record differs from the desired state.
//
// The desired state is derived solely from the fed source state and the
// configuration, so a successful write always makes this return false.
func (k *Keeper) needsAAAARecordWrite() bool {
	if len(k.sourceIPv6Text) == 0 {
		return k.aaaaRecord.ID != ""
	}
	if k.aaaaRecord.ID == "" {
		return true
	}
	return k.aaaaRecord.Content != string(k.sourceIPv6Text) ||
		k.aaaaRecord.Proxied != k.config.AAAARecord.Proxied ||
		k.aaaaRecord.TTL != k.config.AAAARecord.TTL ||
		k.aaaaRecord.Comment != k.config.AAAARecord.Comment ||
		!slices.Equal(k.aaaaRecord.Tags, k.config.AAAARecord.Tags)
}

// buildSvcParams builds the SvcParams for the managed HTTPS DNS record.
func (k *Keeper) buildSvcParams() string {
	var sb strings.Builder
	sb.Grow(len(`ipv4hint="" ipv6hint="" `) + len(k.sourceIPv4Text) + len(k.sourceIPv6Text) + len(k.config.HTTPSRecord.SvcParams))
	if len(k.sourceIPv4Text) > 0 {
		sb.WriteString(`ipv4hint="`)
		sb.Write(k.sourceIPv4Text)
		sb.WriteString(`" `)
	}
	if len(k.sourceIPv6Text) > 0 {
		sb.WriteString(`ipv6hint="`)
		sb.Write(k.sourceIPv6Text)
		sb.WriteString(`" `)
	}
	sb.WriteString(k.config.HTTPSRecord.SvcParams)
	return sb.String()
}

// syncHTTPSRecord synchronizes the managed HTTPS record with the source state.
func (k *Keeper) syncHTTPSRecord(ctx context.Context) (err error) {
	svcParams := k.buildSvcParams()

	if k.httpsRecord.ID == "" {
		k.lastSyncWrites++
		record, err := k.client.CreateDNSRecord(ctx, k.config.ZoneID, &DNSRecord{
			Name: k.domain,
			Type: "HTTPS",
			TTL:  k.config.HTTPSRecord.TTL,
			Data: &DNSRecordData{
				Target:   k.config.HTTPSRecord.Target,
				Value:    svcParams,
				Priority: k.config.HTTPSRecord.Priority,
			},
			Comment: k.config.HTTPSRecord.Comment,
			Tags:    k.config.HTTPSRecord.Tags,
		})
		if err != nil {
			return fmt.Errorf("failed to create HTTPS record: %w", err)
		}
		k.httpsRecord = record
		k.dirtyHTTPS = true
		return nil
	}

	if !k.needsHTTPSRecordWrite(svcParams) {
		return nil
	}

	k.lastSyncWrites++
	record, err := k.client.UpdateDNSRecord(ctx, k.config.ZoneID, k.httpsRecord.ID, &UpdateDNSRecordRequest{
		TTL: k.config.HTTPSRecord.TTL,
		Data: &DNSRecordData{
			Target:   k.config.HTTPSRecord.Target,
			Value:    svcParams,
			Priority: k.config.HTTPSRecord.Priority,
		},
		Comment: &k.config.HTTPSRecord.Comment,
		Tags:    k.config.HTTPSRecord.Tags,
	})
	if err != nil {
		return fmt.Errorf("failed to update HTTPS record: %w", err)
	}
	k.httpsRecord = record
	k.dirtyHTTPS = true

	return nil
}

// needsHTTPSRecordWrite reports whether the HTTPS record differs from the desired state.
//
// The desired state is derived solely from the fed source state and the
// configuration, so a successful write always makes this return false.
func (k *Keeper) needsHTTPSRecordWrite(svcParams string) bool {
	if k.httpsRecord.ID == "" {
		return true
	}
	return k.httpsRecord.Data == nil ||
		k.httpsRecord.TTL != k.config.HTTPSRecord.TTL ||
		k.httpsRecord.Data.Target != k.config.HTTPSRecord.Target ||
		k.httpsRecord.Data.Value != svcParams ||
		k.httpsRecord.Data.Priority != k.config.HTTPSRecord.Priority ||
		k.httpsRecord.Comment != k.config.HTTPSRecord.Comment ||
		!slices.Equal(k.httpsRecord.Tags, k.config.HTTPSRecord.Tags)
}

// recordState is the state of a managed record at a point in time.
type recordState struct {
	record DNSRecord
	exists bool
}

func recordStateOf(r DNSRecord) recordState {
	return recordState{record: r, exists: r.ID != ""}
}

// keeperSnapshot captures the states of all managed records.
type keeperSnapshot struct {
	a     recordState
	aaaa  recordState
	https recordState
}

func (k *Keeper) snapshot() keeperSnapshot {
	return keeperSnapshot{
		a:     recordStateOf(k.aRecord),
		aaaa:  recordStateOf(k.aaaaRecord),
		https: recordStateOf(k.httpsRecord),
	}
}

// rollback restores the managed records to prev after a partially applied sync.
func (k *Keeper) rollback(ctx context.Context, prev keeperSnapshot) error {
	// The caller's context is already canceled; the rollback must still be able
	// to complete, so it gets its own bounded context.
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	var errs []error
	if k.dirtyA {
		errs = append(errs, k.restoreRecord(rbCtx, "A", prev.a, recordStateOf(k.aRecord)))
	}
	if k.dirtyAAAA {
		errs = append(errs, k.restoreRecord(rbCtx, "AAAA", prev.aaaa, recordStateOf(k.aaaaRecord)))
	}
	if k.dirtyHTTPS {
		errs = append(errs, k.restoreRecord(rbCtx, "HTTPS", prev.https, recordStateOf(k.httpsRecord)))
	}

	if err := errors.Join(errs...); err != nil {
		// We no longer know what the zone looks like; force a refetch.
		k.clearFetched()
		return err
	}

	k.aRecord = prev.a.record
	k.aaaaRecord = prev.aaaa.record
	k.httpsRecord = prev.https.record
	return nil
}

// restoreRecord reverts one record from cur back to prev.
func (k *Keeper) restoreRecord(ctx context.Context, typ string, prev, cur recordState) error {
	switch {
	case !prev.exists && !cur.exists:
		return nil

	case !prev.exists:
		// The sync created this record; remove it.
		k.lastSyncWrites++
		if err := k.client.DeleteDNSRecord(ctx, k.config.ZoneID, cur.record.ID); err != nil {
			return fmt.Errorf("failed to delete %s record during rollback: %w", typ, err)
		}
		return nil

	case !cur.exists:
		// The sync deleted this record; recreate it.
		k.lastSyncWrites++
		r := prev.record
		if _, err := k.client.CreateDNSRecord(ctx, k.config.ZoneID, &r); err != nil {
			if errors.Is(err, provider.ErrAPIResponseFailure) {
				// A record with this name and type already exists again. That is
				// the state we were trying to restore, so treat it as success.
				return nil
			}
			return fmt.Errorf("failed to recreate %s record during rollback: %w", typ, err)
		}
		return nil

	default:
		// The sync updated this record; write the previous fields back.
		k.lastSyncWrites++
		req := &UpdateDNSRecordRequest{
			Name:     prev.record.Name,
			Type:     prev.record.Type,
			Content:  prev.record.Content,
			Priority: prev.record.Priority,
			Proxied:  &prev.record.Proxied,
			TTL:      prev.record.TTL,
			Data:     prev.record.Data,
			Comment:  &prev.record.Comment,
			Tags:     prev.record.Tags,
		}
		if _, err := k.client.UpdateDNSRecord(ctx, k.config.ZoneID, cur.record.ID, req); err != nil {
			return fmt.Errorf("failed to restore %s record during rollback: %w", typ, err)
		}
		return nil
	}
}
