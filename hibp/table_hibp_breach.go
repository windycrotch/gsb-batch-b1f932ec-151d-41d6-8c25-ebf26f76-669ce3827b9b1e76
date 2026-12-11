package hibp

import (
	"context"

	"github.com/turbot/steampipe-plugin-hibp/hibp/upstream"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
)

func tableHIBPBreach() *plugin.Table {
	return &plugin.Table{
		Name:        "hibp_breach",
		Description: "Breaches tracked by HIBP.",
		List: &plugin.ListConfig{
			Hydrate:    listBreaches,
			KeyColumns: plugin.OptionalColumns([]string{"is_verified", "domain"}),
		},
		Get: &plugin.GetConfig{
			KeyColumns: plugin.SingleColumn("name"),
			Hydrate:    getBreach,
		},
		Columns: breachColumns(),
	}
}

func listBreaches(ctx context.Context, d *plugin.QueryData, h *plugin.HydrateData) (interface{}, error) {
	client, err := getUpstreamClient(ctx, d)
	if err != nil {
		return nil, err
	}

	query := upstream.DefaultBreachQuery().WithoutTruncate()

	// is_verified = true restricts the API to verified breaches only
	// (includeUnverified=false), preserving the historical mapping.
	if val, ok := d.EqualsQuals["is_verified"]; ok && val.GetBoolValue() {
		query = query.WithoutUnverified()
	}
	// domain is a string qual; an empty value means "no filter".
	if val, ok := d.EqualsQuals["domain"]; ok {
		if domain := val.GetStringValue(); domain != "" {
			query = query.WithDomain(domain)
		}
	}

	breaches, err := client.ListBreaches(ctx, query)
	if err != nil {
		return nil, err
	}

	for _, breach := range breaches {
		// Stop as soon as the query context is canceled or the limit is
		// satisfied; no further rows are streamed and the (already completed)
		// upstream call has released its response body.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		d.StreamListItem(ctx, breach)
		// Context can be cancelled due to manual cancellation or the limit has been hit
		if d.RowsRemaining(ctx) == 0 {
			return nil, nil
		}
	}
	return nil, nil
}

func getBreach(ctx context.Context, d *plugin.QueryData, h *plugin.HydrateData) (interface{}, error) {
	client, err := getUpstreamClient(ctx, d)
	if err != nil {
		return nil, err
	}

	quals := d.EqualsQuals
	name := quals["name"].GetStringValue()

	breach, err := client.GetBreach(ctx, name)
	if err != nil {
		return nil, err
	}

	return breach, nil
}
