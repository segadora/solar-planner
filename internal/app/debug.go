package app

import (
	"log"
	"strings"
)

// debugf logs at debug level: quiet unless LOG_DEBUG is set (to anything
// but 0, false or off). It is for the every-minute routine noise — a job
// that ran and changed nothing — that would otherwise flood the log while
// saying nothing new. Failures and skips are never debug.
func debugf(format string, args ...any) {
	switch strings.ToLower(Env("LOG_DEBUG", "")) {
	case "", "0", "false", "off":
		return
	}
	log.Printf(format, args...)
}
