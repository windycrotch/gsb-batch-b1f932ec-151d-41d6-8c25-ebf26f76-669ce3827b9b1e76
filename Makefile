STEAMPIPE_INSTALL_DIR ?= ~/.steampipe
BUILD_TAGS = netgo

.PHONY: install test acceptance acceptance-repeat race

install:
	go build -o $(STEAMPIPE_INSTALL_DIR)/plugins/hub.steampipe.io/plugins/turbot/hibp@latest/steampipe-plugin-hibp.plugin -tags "${BUILD_TAGS}" *.go

# Run the deterministic unit/integration suite (mock upstream + budgets).
test:
	go test ./... -count=1

# Run the local acceptance reproduction driver once.
acceptance:
	go run ./cmd/acceptance

# Run the full reproducibility script (tests + acceptance twice).
acceptance-repeat:
	bash scripts/run_acceptance.sh

# Race-detector run for the resilience layer and plugin package.
race:
	go test -race ./hibp/upstream/... ./hibp/ -count=1
