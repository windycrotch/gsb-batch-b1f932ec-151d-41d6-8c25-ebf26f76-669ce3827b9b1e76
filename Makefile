STEAMPIPE_INSTALL_DIR ?= ~/.steampipe
BUILD_TAGS = netgo

.PHONY: install test test-race acceptance bench vet

install:
	go build -o $(STEAMPIPE_INSTALL_DIR)/plugins/hub.steampipe.io/plugins/turbot/snowflake@latest/steampipe-plugin-snowflake.plugin -tags "${BUILD_TAGS}" *.go

# Run the full hermetic test suite (core session manager + plugin wiring).
# No real Snowflake credentials or network access are required.
test:
	go test ./... -count=1

# Run the concurrency-sensitive session package under the race detector.
test-race:
	go test -race ./snowflake/session/... -count=1

# Run only the acceptance scenarios that encode the task guarantees, with
# verbose logging of recovery latency and percentile performance numbers.
acceptance:
	go test ./snowflake/session/ -count=1 -v \
		-run 'TestAcceptance|TestNormalQuery|TestCloseThenQuery|TestRefreshFailure|TestDefaultAuthErrorClassifier|TestManagerDoesNotSerialize|TestQueryContextHonors'
	go test ./snowflake/ -count=1 -v -run 'TestConnectWiring|TestClassifySnowflakeAuthError'

# Run the performance benchmarks (the 20-query/5-canceled mix and the
# coalesced-refresh burst).
bench:
	go test ./snowflake/session/ -run '^$$' -bench 'BenchmarkConcurrentMix|BenchmarkTokenRefreshDedup' -benchtime=200x

vet:
	go vet ./...
