//go:build !windows

package vc5

import (
	"log/syslog"
)

// syslogSink returns a channel which forwards log entries to the local
// syslog daemon. On platforms without a syslog implementation this is
// replaced by syslog_windows.go.
func syslogSink() chan ent {

	s, err := syslog.New(syslog.LOG_WARNING|syslog.LOG_DAEMON, "")

	if err != nil {
		return nil
	}

	c := make(chan ent, 1000)

	go func() {
		for e := range c {
			switch e.level {
			case EMERG:
				s.Emerg(e.text)
			case ALERT:
				s.Alert(e.text)
			case CRIT:
				s.Crit(e.text)
			case ERR:
				s.Err(e.text)
			case WARNING:
				s.Warning(e.text)
			case NOTICE:
				s.Notice(e.text)
			case INFO:
				s.Info(e.text)
			case DEBUG:
				s.Debug(e.text)
			}
		}
	}()

	return c
}
