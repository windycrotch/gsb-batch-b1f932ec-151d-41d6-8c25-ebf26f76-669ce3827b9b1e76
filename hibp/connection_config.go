package hibp

import (
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
)

type HibpConfig struct {
	ApiKey *string `hcl:"api_key"`
	// BaseURL optionally overrides the HIBP API root. It is primarily used by
	// local acceptance tests against a mock upstream; when set it is used for
	// both the v3 API and the Pwned Passwords range endpoint (a single mock
	// server serving all paths). The HIBP_BASE_URL / HIBP_API_BASE_URL /
	// HIBP_PWD_BASE_URL environment variables provide the same override
	// without changing the connection config.
	BaseURL *string `hcl:"base_url"`
}

func ConfigInstance() interface{} {
	return &HibpConfig{}
}

func GetConfig(connection *plugin.Connection) HibpConfig {
	if connection == nil || connection.GetConfig() == nil {
		return HibpConfig{}
	}

	config, _ := connection.GetConfig().(HibpConfig)
	return config
}
