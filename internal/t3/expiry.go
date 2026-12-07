package t3

import (
	"context"
	"log/slog"
	"time"
)

// T3 issues no refresh token (docs/t3-mcp-auth.md), and the responder reads
// its token once at startup. Once the token expires every T3 call fails, so
// the log warns before that.

// ExpiryWarning is how long before the token expires the log starts warning.
const ExpiryWarning = 7 * 24 * time.Hour

// LogExpiry logs when the token expires: as a warning once that is within
// ExpiryWarning, and as an error once it has passed.
func LogExpiry(log *slog.Logger, expires, now time.Time) {
	left := expires.Sub(now)

	switch {
	case left <= 0:
		log.Error("The T3 token has expired: renew it with t3-auth and restart the responder (docs/t3-mcp-auth.md)", "expired", expires)
	case left <= ExpiryWarning:
		log.Warn("The T3 token expires soon: renew it with t3-auth and restart the responder (docs/t3-mcp-auth.md)", "expires", expires)
	default:
		log.Info("The T3 token is valid", "expires", expires)
	}
}

// WatchExpiry checks the token's expiry daily until ctx ends, and logs it
// once that is within ExpiryWarning.
func WatchExpiry(ctx context.Context, expires time.Time, log *slog.Logger) error {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			if expires.Sub(now) <= ExpiryWarning {
				LogExpiry(log, expires, now)
			}
		}
	}
}
