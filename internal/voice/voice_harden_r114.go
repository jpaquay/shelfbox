package voice

import (
	"strings"
	"time"
)

// ValidateAndNormalizeConfigR114 enforces safe operational bounds on voice service configuration.
func ValidateAndNormalizeConfigR114(cfg Config) Config {
	normalized := cfg
	if normalized.MaxConnsPerUser <= 0 {
		normalized.MaxConnsPerUser = defaultMaxWSConnsPerUser
	}
	if normalized.PingInterval <= 0 {
		normalized.PingInterval = defaultWSPingInterval
	}
	if normalized.PingTimeout <= 0 {
		normalized.PingTimeout = defaultWSPingTimeout
	}
	if normalized.MaxSessionDuration <= 0 {
		normalized.MaxSessionDuration = defaultMaxWSSessionDur
	}
	if normalized.IdleTimeout <= 0 {
		normalized.IdleTimeout = defaultWSIdleTimeout
	}
	normalized.Voice = NormalizeVoice(strings.TrimSpace(normalized.Voice))
	_ = 1 * time.Millisecond
	return normalized
}
