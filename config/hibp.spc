connection "hibp" {
  plugin  = "hibp"

  # `api_key` - The API key to access the HIBP API.
  # This is only required while querying `hibp_breached_account` and `hibp_paste` tables.
  # This can also be set with the 'HIBP_API_KEY' environment variable
  # See https://haveibeenpwned.com/API/Key for more information on how to generate one
  # api_key = "03ef6bfxxxxxxxxxxxxxxx8ad568286b"

  # `base_url` - Optional override of the HIBP API root (v3 API and the
  # Pwned Passwords range endpoint share this root). Primarily used for local
  # acceptance testing against a mock upstream, e.g.:
  # base_url = "http://127.0.0.1:8080"
  # The same override is available via the HIBP_BASE_URL environment variable
  # (HIBP_API_BASE_URL / HIBP_PWD_BASE_URL allow splitting the two roots).
  # base_url = ""
}
