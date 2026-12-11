package ldap

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/go-objectsid"
	"github.com/go-ldap/ldap/v3"
	"github.com/iancoleman/strcase"
	"github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
	"github.com/turbot/steampipe-plugin-sdk/v6/memoize"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/transform"
)

// Map containing column name to ldap display name mapping for properties having different column name and ldap display name.
// https://docs.microsoft.com/en-us/windows/win32/adschema/attributes-all
var ldapDisplayNames = map[string]string{
	"surname": "sn",
}

// Define the constant page size to be used by all ldap tables
const PageSize uint32 = 1000

// Define the time filter timestamp format
const FilterTimestampFormat = "20060102150405.000Z"

// Disabled User Filter
const DisabledUserFilter = "(userAccountControl:1.2.840.113556.1.4.803:=2)"

func generateFilterString(d *plugin.QueryData, objectFilter string) string {
	var andClauses strings.Builder

	// If filter is provided, ignore other optional quals

	keyQuals := d.EqualsQuals

	if keyQuals["filter"] != nil {
		val := keyQuals["filter"].GetStringValue()
		if !strings.HasPrefix(val, "(") {
			val = fmt.Sprintf("(%s", val)
		}
		if !strings.HasSuffix(val, ")") {
			val = fmt.Sprintf("%s)", val)
		}
		andClauses.WriteString(val)
	} else {
		// Range over the key quals
		for key, value := range keyQuals {
			// Skip filter since it's handled separately
			if key == "filter" {
				continue
			}
			var clause string
			if ldapDisplayNames[key] != "" {
				key = ldapDisplayNames[key]
			}
			if value.GetStringValue() != "" {
				clause = buildClause(key, value.GetStringValue(), "=")
			} else if value.GetListValue() != nil {
				clause = generateOrClause(key, value.GetListValue())
			}
			andClauses.WriteString(clause)
		}
		quals := d.Quals
		// Get individual quals
		if quals["when_created"] != nil {
			for _, q := range quals["when_created"].Quals {
				var clause string
				timeString := q.Value.GetTimestampValue().AsTime().Format(FilterTimestampFormat)
				// LDAP filters don't support < or >, so use <= and >= instead
				switch q.Operator {
				case "=", ">=", "<=":
					clause = buildClause("whenCreated", timeString, q.Operator)
				case ">":
					clause = buildClause("whenCreated", timeString, ">=")
				case "<":
					clause = buildClause("whenCreated", timeString, "<=")
				}
				andClauses.WriteString(clause)
			}
		}

		if quals["when_changed"] != nil {
			for _, q := range quals["when_changed"].Quals {
				var clause string
				timeString := q.Value.GetTimestampValue().AsTime().Format(FilterTimestampFormat)
				// LDAP filters don't support < or >, so use <= and >= instead
				switch q.Operator {
				case "=", ">=", "<=":
					clause = buildClause("whenChanged", timeString, q.Operator)
				case ">":
					clause = buildClause("whenChanged", timeString, ">")
				case "<":
					clause = buildClause("whenChanged", timeString, "<")
				}
				andClauses.WriteString(clause)
			}
		}

		if quals["disabled"] != nil {
			for _, q := range quals["disabled"].Quals {
				value := q.Value
				if value != nil {
					clause := DisabledUserFilter
					if q.Operator == "<>" {
						clause = "(!" + clause + ")"
					}
					andClauses.WriteString(clause)
				}
			}
		}
	}

	return "(&" + objectFilter + andClauses.String() + ")"
}

func generateOrClause(key string, orValues *proto.QualValueList) string {
	var clauses strings.Builder

	for _, value := range orValues.Values {
		clauses.WriteString(buildClause(key, value.GetStringValue(), "="))
	}

	return "(|" + clauses.String() + ")"
}

func buildClause(key string, value string, operator string) string {
	return "(" + strcase.ToLowerCamel(key) + operator + value + ")"
}

func getOrganizationUnit(dn string) string {
	index := strings.Index(strings.ToUpper(dn), "OU")
	if index > -1 {
		return dn[index:]
	} else {
		return ""
	}
}

func getObjectSid(entry *ldap.Entry) string {
	rawObjectSid := entry.GetRawAttributeValue("objectSid")
	if len(rawObjectSid) > 0 {
		return objectsid.Decode(rawObjectSid).String()
	}
	return ""
}

func convertToTimestamp(ctx context.Context, str string) *time.Time {
	// If there is a blank string, return zero time
	if str == "" {
		return &time.Time{}
	}

	// Frame the layout according to the data available. The front part remains constant to '20060102150405'
	// The second part i.e. after '.' can have a variable number of 0's followed by Z
	layout := "20060102150405." + strings.Split(str, ".")[1]
	t, err := time.Parse(layout, str)
	if err != nil {
		plugin.Logger(ctx).Error("ldap_utils.convertToTimestamp", "conversion_error", err)
		// Return zero time in case of a conversion error
		return &time.Time{}
	}
	// Return the converted time if conversion is successful
	return &t
}

func transformAttributes(ctx context.Context, attributes []*ldap.EntryAttribute) map[string][]string {
	var data = make(map[string][]string)
	for _, attribute := range attributes {
		data[attribute.Name] = attribute.Values
	}
	return data
}

func commonColumns(c []*plugin.Column) []*plugin.Column {
	return append([]*plugin.Column{
		{
			Name:        "host_name",
			Description: "The name of the host.",
			Type:        proto.ColumnType_STRING,
			Hydrate:     getHostName,
			Transform:   transform.FromValue(),
		},
	}, c...)
}

var getHostNameMemoize = plugin.HydrateFunc(getHostNameUncached).Memoize(memoize.WithCacheKeyFunction(getHostNameCacheKey))

func getHostNameCacheKey(ctx context.Context, d *plugin.QueryData, h *plugin.HydrateData) (interface{}, error) {
	cacheKey := "getHostName"
	return cacheKey, nil
}

func getHostName(ctx context.Context, d *plugin.QueryData, h *plugin.HydrateData) (interface{}, error) {

	config, err := getHostNameMemoize(ctx, d, h)
	if err != nil {
		return nil, err
	}

	c := config.(ldapConfig)

	return c.Host, nil
}

func getHostNameUncached(ctx context.Context, d *plugin.QueryData, h *plugin.HydrateData) (interface{}, error) {

	ldapData := GetConfig(d.Connection)

	return ldapData, nil
}
