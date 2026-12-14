package quota

import (
	"strings"
	"testing"
	"time"

	"kleinia.io/llmgw/internal/store"
)

var base = time.Date(2026, 11, 29, 9, 30, 15, 0, time.UTC)

func TestCheckUnlimited(t *testing.T) {
	v := Check(store.Window{RPM: 1_000_000, TPM: 1_000_000_000, Daily: 1_000_000_000}, Reserved{}, 10_000, Limits{}, base)
	if !v.Allowed || v.Reason != "" || v.RetryAfterSec != 0 {
		t.Errorf("no limits: %+v; want allowed", v)
	}
}

func TestCheckRPM(t *testing.T) {
	lim := Limits{RPM: ptr(10)}
	if v := Check(store.Window{RPM: 9}, Reserved{}, 0, lim, base); !v.Allowed {
		t.Errorf("rpm 9 under limit 10 denied: %+v", v)
	}
	used := store.Window{RPM: 10, RPMResetsAt: base.Add(37 * time.Second)}
	v := Check(used, Reserved{}, 0, lim, base)
	if v.Allowed {
		t.Fatalf("rpm 10 at limit 10 allowed: %+v", v)
	}
	if !strings.Contains(v.Reason, "10") {
		t.Errorf("reason %q lacks the numbers", v.Reason)
	}
	// The hint is the distance to the oldest request leaving the window,
	// not the next wall-clock minute boundary.
	if v.RetryAfterSec != 37 {
		t.Errorf("RetryAfterSec = %d; want 37", v.RetryAfterSec)
	}
}

func TestCheckInFlightReservations(t *testing.T) {
	// 2 completed + 1 in flight against RPM 3: the fourth request is denied
	// even though the ledger only shows two rows.
	lim := Limits{RPM: ptr(3)}
	v := Check(store.Window{RPM: 2}, Reserved{Requests: 1}, 0, lim, base)
	if v.Allowed {
		t.Fatalf("2 done + 1 in flight against rpm 3 allowed: %+v", v)
	}
	if !strings.Contains(v.Reason, "1 in flight") {
		t.Errorf("reason %q should name the in-flight count", v.Reason)
	}
	// A window that has not aged anything out yet still yields a usable hint.
	if v.RetryAfterSec != 1 {
		t.Errorf("RetryAfterSec = %d; want 1 with an empty reset time", v.RetryAfterSec)
	}
}

func TestCheckTPMCountsEstimateAndReservations(t *testing.T) {
	lim := Limits{TPM: ptr(1000)}
	if v := Check(store.Window{TPM: 900}, Reserved{}, 99, lim, base); !v.Allowed {
		t.Errorf("900 used + 99 estimated under limit 1000 denied: %+v", v)
	}
	v := Check(store.Window{TPM: 900, TPMResetsAt: base.Add(12 * time.Second)}, Reserved{Tokens: 50}, 51, lim, base)
	if v.Allowed || !strings.Contains(v.Reason, "1000") {
		t.Fatalf("900 used + 50 reserved + 51 estimated over limit 1000: %+v; want denial", v)
	}
	if v.RetryAfterSec != 12 {
		t.Errorf("RetryAfterSec = %d; want 12", v.RetryAfterSec)
	}
	// A single request larger than the whole budget is refused up front.
	v = Check(store.Window{}, Reserved{}, 11_000, Limits{TPM: ptr(1000)}, base)
	if v.Allowed {
		t.Errorf("11k-token request against tpm 1000 allowed: %+v", v)
	}
}

func TestCheckDailyTokens(t *testing.T) {
	lim := Limits{DailyTokens: ptr(5000)}
	midnight := time.Date(2026, 11, 30, 0, 0, 0, 0, base.Location())
	if v := Check(store.Window{Daily: 4999, DailyResetsAt: midnight}, Reserved{}, 1, lim, base); !v.Allowed {
		t.Errorf("daily 4999 + 1 under limit denied: %+v", v)
	}
	v := Check(store.Window{Daily: 4999, DailyResetsAt: midnight}, Reserved{}, 2, lim, base)
	if v.Allowed || !strings.Contains(v.Reason, "5000") {
		t.Fatalf("daily 4999 + 2 over limit = %+v; want denial with numbers", v)
	}
	// The hint points at the next local midnight (14h29m45s away).
	if want := 14*3600 + 29*60 + 45; v.RetryAfterSec != want {
		t.Errorf("RetryAfterSec = %d; want %d", v.RetryAfterSec, want)
	}
	if !strings.Contains(v.Reason, "00:00 local time") {
		t.Errorf("reason %q should say the window is the local day", v.Reason)
	}
}

func TestCheckOrderRPMFirst(t *testing.T) {
	lim := Limits{RPM: ptr(1), TPM: ptr(1), DailyTokens: ptr(1)}
	full := store.Window{RPM: 1, TPM: 1, Daily: 1}
	if v := Check(full, Reserved{}, 0, lim, base); v.Allowed || !strings.Contains(v.Reason, "rpm") {
		t.Errorf("all limits hit = %+v; want the rpm denial first", v)
	}
	if v := Check(store.Window{TPM: 1, Daily: 1}, Reserved{}, 0, lim, base); v.Allowed || !strings.Contains(v.Reason, "tpm") {
		t.Errorf("rpm clear = %+v; want the tpm denial", v)
	}
	if v := Check(store.Window{Daily: 1}, Reserved{}, 0, lim, base); v.Allowed || !strings.Contains(v.Reason, "daily") {
		t.Errorf("minute windows clear = %+v; want the daily denial", v)
	}
}

func TestLimitsWithNilFields(t *testing.T) {
	// Only daily set: high rpm/tpm must not deny.
	lim := Limits{DailyTokens: ptr(5)}
	if v := Check(store.Window{RPM: 10_000, TPM: 10_000_000, Daily: 4}, Reserved{}, 0, lim, base); !v.Allowed {
		t.Errorf("unset limits denied: %+v", v)
	}
	if v := Check(store.Window{Daily: 5}, Reserved{}, 0, lim, base); v.Allowed {
		t.Errorf("daily at limit allowed: %+v", v)
	}
}

func ptr(v int64) *int64 { return &v }
