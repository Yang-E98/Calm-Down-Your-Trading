package trigger

import (
	"time"
)

type Config struct {
	MaxBasicSubs       int
	StaleAfter         time.Duration
	MaxFutureSkew      time.Duration
	QueueSlots         int
	Evaluate           bool
	Lease              time.Duration
	SendTimeout        time.Duration
	UnsubHold          time.Duration
	ReconcileEvery     time.Duration
	DegradedAlertEvery time.Duration
	OutboxPoll         time.Duration
	ExpireEvery        time.Duration
}

func DefaultConfig() Config {
	return Config{
		MaxBasicSubs:       80,
		StaleAfter:         120 * time.Second,
		MaxFutureSkew:      30 * time.Second,
		QueueSlots:         1024,
		Evaluate:           true,
		Lease:              30 * time.Second,
		SendTimeout:        10 * time.Second,
		UnsubHold:          60 * time.Second,
		ReconcileEvery:     15 * time.Second,
		DegradedAlertEvery: 5 * time.Minute,
		OutboxPoll:         200 * time.Millisecond,
		ExpireEvery:        30 * time.Second,
	}
}
