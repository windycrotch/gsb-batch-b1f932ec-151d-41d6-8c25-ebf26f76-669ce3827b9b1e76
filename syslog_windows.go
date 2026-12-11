//go:build windows

package vc5

// syslogSink is not available on Windows; logging to syslog is silently
// disabled there. The console and webhook/Elasticsearch sinks are
// unaffected.
func syslogSink() chan ent {
	return nil
}
