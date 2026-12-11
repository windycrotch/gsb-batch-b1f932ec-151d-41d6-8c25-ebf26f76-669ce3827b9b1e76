STEAMPIPE_INSTALL_DIR ?= ~/.steampipe
BUILD_TAGS = netgo
install:
	go build -o $(STEAMPIPE_INSTALL_DIR)/plugins/hub.steampipe.io/plugins/turbot/ldap@latest/steampipe-plugin-ldap.plugin -tags "${BUILD_TAGS}" *.go

# Run the resilience test suite against the local simulated directory
# (ldap/ldaptest): reconnect, paging isolation, cancellation, concurrency,
# latency and memory checks. No real LDAP server is required.
test:
	go test -count=1 -v -timeout 300s ./ldap/...

bench:
	go test -count=1 -run='^$$' -bench=BenchmarkListEntries -benchtime=20x ./ldap/
