// Package quota decides whether an identity may make one more request given
// its live usage windows, what it already has in flight, and its limits.
//
// Check is a pure decision function: the server feeds in the windows read
// from the usage ledger (store.KeyWindows / store.AidWindows), the
// reservations it tracks for requests still being served and an estimate of
// the new request's token count, and turns the verdict into a 429 with
// Retry-After when denied.
package quota

import (
	"fmt"
	"time"

	"kleinia.io/llmgw/internal/store"
)

// Limits are a key's quota ceilings. A nil field means unlimited.
type Limits struct {
	RPM         *int64 // requests per rolling 60s
	TPM         *int64 // input+output tokens per rolling 60s
	DailyTokens *int64 // input+output tokens per local calendar day
}

// Reserved is what the identity currently has in flight — requests that
// were admitted but have not reached the ledger yet, so the usage windows do
// not see them — excluding the request being checked. Tokens is the sum of
// their admitted token estimates.
type Reserved struct {
	Requests int64
	Tokens   int64
}

// Verdict is Check's decision. When Allowed is false, Reason is a
// human-readable explanation with the numbers involved and RetryAfterSec a
// positive hint for the Retry-After header.
type Verdict struct {
	Allowed       bool
	Reason        string
	RetryAfterSec int
}

// Check evaluates RPM, then TPM, then daily tokens and returns the first
// limit that would be exceeded.
//
// Requests already in flight count against RPM and their estimates against
// the token limits, and estTokens (the new request's own estimate) counts
// against the token limits as well, so a burst of concurrent requests cannot
// all slip past a check that only looks at completed rows. RetryAfterSec is
// the whole seconds until the window that denied frees up (at least 1).
func Check(used store.Window, reserved Reserved, estTokens int64, lim Limits, now time.Time) Verdict {
	if estTokens < 1 {
		estTokens = 1 // every request costs at least one token
	}
	if lim.RPM != nil && used.RPM+reserved.Requests >= *lim.RPM {
		return Verdict{
			Allowed: false,
			Reason: fmt.Sprintf("rpm limit %d reached (%d requests in the last 60s, %d in flight)",
				*lim.RPM, used.RPM, reserved.Requests),
			RetryAfterSec: secondsUntil(used.RPMResetsAt, now),
		}
	}
	if lim.TPM != nil && used.TPM+reserved.Tokens+estTokens > *lim.TPM {
		return Verdict{
			Allowed: false,
			Reason: fmt.Sprintf("tpm limit %d reached (%d tokens in the last 60s, %d in flight, %d estimated for this request)",
				*lim.TPM, used.TPM, reserved.Tokens, estTokens),
			RetryAfterSec: secondsUntil(used.TPMResetsAt, now),
		}
	}
	if lim.DailyTokens != nil && used.Daily+reserved.Tokens+estTokens > *lim.DailyTokens {
		return Verdict{
			Allowed: false,
			Reason: fmt.Sprintf("daily token limit %d reached (%d tokens since 00:00 local time)",
				*lim.DailyTokens, used.Daily),
			RetryAfterSec: secondsUntil(used.DailyResetsAt, now),
		}
	}
	return Verdict{Allowed: true}
}

// secondsUntil returns the whole seconds from now until t, at least 1. A zero
// t (a window with nothing to age out) gives 1: the next retry is gated by an
// in-flight request completing, which cannot be predicted.
func secondsUntil(t, now time.Time) int {
	if t.IsZero() {
		return 1
	}
	d := t.Sub(now)
	if d < time.Second {
		return 1
	}
	return int((d + time.Second - 1) / time.Second) // ceil
}
