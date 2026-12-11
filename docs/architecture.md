---
title: Architecture
description: How transceiver-exporter talks to ethtool and what happens during one scrape.
---

# Architecture

`transceiver-exporter` is a single Go binary with no background workers, no caching layer, and no
persistent state between scrapes. Everything happens synchronously, once, per HTTP request to the
metrics path.

## Request path

1. **HTTP request arrives** at `-web.telemetry-path` (default `/metrics`).
2. `newMetricsHandler` (in [`main.go`](https://github.com/rknightion/transceiver-exporter/blob/main/main.go))
   builds a **fresh `prometheus.Registry`** and a fresh `TransceiverCollector` for this request
   only, parameterized by the current flag values (include/exclude lists and regexes, the
   interface-features toggle, and the dBm power-unit toggle). Nothing is reused or cached across
   requests.
3. The registry's `Collect` invokes the collector, which:
   - **Enumerates interfaces** via the scrape's `Source`, applying the loopback-always-excluded rule
     and the configured include/exclude filters (see
     [Configuration](configuration.md#interface-filtering-rules)).
   - **Reads a bounded number of interfaces at once** (8 by default). Each read opens its own
     short-lived `ethtool` handle (`ethtool.NewEthtool()`, from
     [`wobcom/go-ethtool`](https://github.com/wobcom/go-ethtool)), pulls both the driver info
     (`ETHTOOL_GDRVINFO`-equivalent) and the module EEPROM (`get_module_info`/`get_module_eeprom`)
     over `SIOCETHTOOL` ioctls, and closes the handle. Interfaces are therefore independent: one
     slow or failing NIC neither blocks nor poisons the others.
   - Converts what comes back into Prometheus gauges and writes them to the metrics channel.
4. `promhttp.HandlerFor` serializes the registry's collected metrics into the Prometheus text
   exposition format and writes the HTTP response.

Because everything is per-request, a flag like `-collector.optical-power-in-dbm` or an interface
filter takes effect on the very next scrape - there is nothing to restart or invalidate.

## Scrape lifecycle

A scrape is a job with a start and an end, not a fire-and-forget pass:

- **Request-scoped context.** The handler derives a context from the incoming request, so a scraper
  that disconnects cancels its own scrape. Shutdown cancels every in-flight scrape through a second
  context, on the same derivation.
- **Cancellation stops work.** Once the context is cancelled the collector starts no new interface
  reads, and the reads already running return as soon as they observe the cancellation. `Collect`
  does not wait on a read that is stuck in the kernel past the deadline.
- **Failure is per interface.** A read that errors is logged and skipped; the interfaces that were
  read successfully are exported in full and the response stays `200 OK`.

## Failure isolation

Collection failures are handled at two levels, both non-fatal to the HTTP response:

- **Source-level failure** (enumerating interfaces fails) aborts the interface pass for that
  scrape; the response is still `200 OK`, just empty of transceiver metrics.
- **Interface-level failure** (one interface's read errors) is logged and that interface is
  skipped; every other interface in the same scrape is unaffected.

Errors are logged by the collector at ERROR level as each read completes. There is no shared error
channel or supervisor goroutine: each read reports its own result, which keeps scrapes independent
under concurrent load.

## Process lifecycle and shutdown

The process serves two listeners: the metrics endpoint and the loopback health endpoint. On
`SIGINT`/`SIGTERM` it shuts down in a fixed order:

1. `/healthz` reports unhealthy (`503`), so a probe observes the drain rather than a vanished port.
2. The metrics server stops accepting new scrapes and waits for in-flight ones, bounded by 5
   seconds. Cancelling the scrape context at the deadline releases any read still blocked.
3. The metrics listener closes, then the health listener closes. Both ports can be rebound by a
   restarted process.

## Why per-scrape, not a polling loop

There is no interval, no ticker, and no in-memory metric cache: each scrape does the ioctl work
fresh. This keeps the implementation simple and the data always current as of the scrape instant,
at the cost of the ioctl work happening on the Prometheus scrape's own request latency rather than
being amortized in the background. In practice this is cheap - the ioctl calls are local kernel
calls with no network round trip - but it does mean a very short scrape timeout on a host with many
interfaces could, in principle, be tighter than on an exporter that serves from a pre-populated
cache.

## Package layout

| Package | Role |
|---|---|
| `main` (repo root) | Flag parsing, HTTP servers, lifecycle and shutdown, wiring the collector into a `promhttp` handler. |
| `internal/health` | Loopback-only `/healthz` HTTP server, its health state, and the probe used by `-healthcheck` and the container healthcheck. |
| `transceiver-collector` | The `prometheus.Collector` implementation: the `Source` boundary, interface enumeration/filtering, bounded concurrent reads, EEPROM-to-metric translation, and the mW-to-dBm conversion. |
| [`wobcom/go-ethtool`](https://github.com/wobcom/go-ethtool) (external dependency) | The actual `ethtool` ioctl calls and EEPROM parsing this exporter is built on. |

`Source` is the seam between the collector and the kernel. Production uses `EthtoolSource`;
tests substitute a simulated source to build many interfaces, failing interfaces and slow
interfaces without hardware. `ReadInterface` is Linux-only, so the exporter still builds and the
rest of its tests run on other platforms.
