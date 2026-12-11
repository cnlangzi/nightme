package wfe

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Cron is a cron expression: it says when it fires.
//
// The zero time means the expression never fires again.
//
// The interface keeps the parser of the package out of its API: the
// callers of a workflow speak in moments, not in cron.
type Cron interface {
	// Next returns the moment the expression fires next after t.
	Next(t time.Time) time.Time
}

// cronParser reads the standard 5-field cron expression: minute, hour,
// day of month, month, day of week.
//
// The parser takes no descriptor and no seconds: the expression of a
// workflow is the one a person reads in a crontab.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ParseCron reads a cron expression and returns the schedule it stands
// for.
//
// Only the standard 5 fields are accepted: `minute hour dom mon dow`.
// A seconds field, a descriptor (`@daily`) and a timezone prefix are
// refused — the expression is read in the timezone of the daemon.
func ParseCron(spec string) (Cron, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil, fmt.Errorf("the cron expression is empty")
	}
	if strings.HasPrefix(trimmed, "TZ=") || strings.HasPrefix(trimmed, "CRON_TZ=") {
		return nil, fmt.Errorf("%q names a timezone: the cron expression is read in the timezone of the daemon", trimmed)
	}
	sched, err := cronParser.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%q is not a 5-field cron expression (minute hour dom mon dow): %w", trimmed, err)
	}
	return sched, nil
}
