package hibp

import (
	"context"

	"github.com/turbot/steampipe-plugin-hibp/hibp/upstream"
	"github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/transform"
)

func tableHIBPBreachedAccount() *plugin.Table {
	return &plugin.Table{
		Name:        "hibp_breached_account",
		Description: "Breached accounts tracked by HIBP.",
		List: &plugin.ListConfig{
			Hydrate: listBreachedAccounts,
			KeyColumns: plugin.KeyColumnSlice{
				{Name: "account", Require: plugin.Required},
				{Name: "is_verified", Require: plugin.Optional},
				{Name: "domain", Require: plugin.Optional},
			},
			IgnoreConfig: &plugin.IgnoreConfig{ShouldIgnoreErrorFunc: ignore404Error},
		},
		Get: &plugin.GetConfig{
			KeyColumns:   plugin.SingleColumn("name"),
			Hydrate:      getBreach,
			IgnoreConfig: &plugin.IgnoreConfig{ShouldIgnoreErrorFunc: ignore404Error},
		},
		Columns: append(breachColumns(), &plugin.Column{
			Name:        "account",
			Type:        proto.ColumnType_STRING,
			Description: "The email or phone account that was found in the breach (this field is required).",
			Transform:   transform.FromQual("account"),
		}),
	}
}

func listBreachedAccounts(ctx context.Context, d *plugin.QueryData, h *plugin.HydrateData) (interface{}, error) {
	client, err := getUpstreamClient(ctx, d)
	if err != nil {
		return nil, err
	}

	quals := d.EqualsQuals
	account := quals["account"].GetStringValue()

	query := upstream.DefaultBreachQuery().WithoutTruncate()

	if val, ok := d.EqualsQuals["is_verified"]; ok && val.GetBoolValue() {
		query = query.WithoutUnverified()
	}
	if val, ok := d.EqualsQuals["domain"]; ok {
		if domain := val.GetStringValue(); domain != "" {
			query = query.WithDomain(domain)
		}
	}

	breaches, err := client.BreachedAccount(ctx, account, query)
	if err != nil {
		return nil, err
	}

	for _, breach := range breaches {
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
