package scheduler

// SCHED-GAP-17096 — the gateway_rate_limited retry-soon window.
//
// A tick the harness DEFERRED on the gateway's own saturation wall
// (bookGatewayTransportDeferral stamps error "gateway_rate_limited: …" on a
// DEFERRED row) is not a consumed iteration, but re-spawning the lane on the
// instant next evaluation slam straight back into the same 429 — while
// today's cooldown-pacing makes a long-cadence lane (cadence > the AC's 1h)
// wait its FULL cadence before the retry. The measured gap: a 24h-cadence
// lane deferred at 09:01 does not retry until the next day.
//
// The fix leases a bounded middle ground, derived from the STORED row shape
// only (no second vocabulary): a lane whose last terminal tick is
// status='deferred' carrying the gateway_rate_limited marker retries after
// 12min + deterministic per-lane jitter (0-3min, hash of the lane name) —
// a total window of [12min, 15min], inside the AC's "~15min" budget —
// bounded by a 3-consecutive-retry cap that falls back to normal cadence,
// the same shape SCHED-GAP-17089's infra requeue uses. While the window is
// pending (DueAt in the future) the lane is deferred on EVERY selection
// path — never the seconds-later storm; when the window elapses the lane
// is admitted ahead of its cadence with a named reason
// (AdmissionReasonGatewayRetrySoon). Any other terminal shape — a
// provider-side error text that carries no marker, a FAILED tick, a lane
// past the cap — is simply ABSENT from the map and keeps its pre-existing
// pacing: the provider-429 long-cooldown arm is the absence, fail-closed.
//
// The predicate is consulted by the same surfaces the 17089 requeue rides:
// the ONE shared gate (schedgap1666.go — every entry point), the three
// packer selection paths, and the GAP-043 eligibility mirror, so the
// mirror's answer can never disagree with what actually packed.

import (
	"database/sql"
	"hash/fnv"
	"log"
	"time"
)

const (
	// GatewayRateLimitedRetryDelay is the floor of the retry window: the
	// lane does not retry for at least 12 minutes after the deferral —
	// long enough for a saturated gateway pool to drain (the 429's own
	// "too many concurrent runs" shape), short enough to be useful.
	GatewayRateLimitedRetryDelay = 12 * time.Minute
	// GatewayRateLimitedRetryJitter is the deterministic per-lane jitter
	// added on top of the delay: [0, 3min), so the fleet never retires on
	// one synchronized instant (anti-herd spacing, the SCHED-GAP-136
	// reasoning at fleet scale). Deterministic — a hash of the lane name,
	// not a random draw — so every surface (gate, packers, mirror)
	// derives the SAME DueAt for the same lane and the GAP-043 mirror
	// cannot drift from the packers on jitter.
	GatewayRateLimitedRetryJitter = 3 * time.Minute
	// GatewayRateLimitedRetryCap is the 3-consecutive-retry cap. It counts
	// consecutive gateway_rate_limited DEFERRALS at the tail of the lane's
	// tick history (NOT projects.consecutive_failures — the deferred status
	// never touches that counter, SCHED-GAP-133/203, and must stay that
	// way). At/after the cap the lane paces on its normal cadence: the
	// gateway is persistently saturated for this lane and a 15-min retry
	// loop would only feed it.
	GatewayRateLimitedRetryCap = 3

	// AdmissionReasonGatewayRetryWindow is the deferral reason while the
	// lane is inside its window (DueAt in the future). Carries
	// cooldown_remaining_s as the countdown to DueAt.
	AdmissionReasonGatewayRetryWindow = "gateway_retry_window"
	// AdmissionReasonGatewayRetrySoon is the admission reason when the
	// window has elapsed and the lane is admitted ahead of its cadence.
	AdmissionReasonGatewayRetrySoon = "gateway_retry_soon"

	// gatewayRateLimitedMarker is the exact error prefix
	// bookGatewayTransportDeferral stamps on a gateway-429 deferral
	// (spawn.go). The stored row IS the single vocabulary authority: this
	// file reads the marker, it never re-derives the classification.
	gatewayRateLimitedMarker = "gateway_rate_limited:"
)

// gatewayRateLimitedRetry is one lane's derived retry state.
type gatewayRateLimitedRetry struct {
	// DueAt is the instant the lane may retry: the deferral's
	// completed_at + GatewayRateLimitedRetryDelay + the lane's
	// deterministic jitter slice.
	DueAt time.Time
	// Streak is the trailing count of consecutive gateway_rate_limited
	// deferrals, read back from the ticks table (>= 1 here: the row that
	// produced this entry is itself one). Streak >=
	// GatewayRateLimitedRetryCap means normal cadence.
	Streak int
}

// gatewayRateLimitedDueAt derives the deterministic due instant: the
// deferral's completed_at plus the shared delay plus the lane's fixed
// [0, jitter) slot. Pure function of (completedAt, lane) — the property the
// gate/packer/mirror agreement rests on.
func gatewayRateLimitedDueAt(deferredAt time.Time, lane string) time.Time {
	h := fnv.New32a()
	_, _ = h.Write([]byte(lane))
	j := time.Duration(h.Sum32()%uint32(GatewayRateLimitedRetryJitter/time.Second)) * time.Second
	return deferredAt.Add(GatewayRateLimitedRetryDelay + j)
}

// gatewayRetryPending reports whether the lane is INSIDE its retry window:
// it must not spawn yet (whatever its cadence arithmetic says).
func gatewayRetryPending(gr gatewayRateLimitedRetry, now time.Time) bool {
	return gr.Streak < GatewayRateLimitedRetryCap && now.Before(gr.DueAt)
}

// gatewayRetryDue reports whether the window has elapsed and the streak is
// below the cap: the lane may be admitted ahead of its normal cadence.
func gatewayRetryDue(gr gatewayRateLimitedRetry, now time.Time) bool {
	return gr.Streak < GatewayRateLimitedRetryCap && !now.Before(gr.DueAt)
}

// gatewayRetryEntry maps a loaded map onto the shared gate's request field:
// the lane's retry state as a pointer, or nil when the lane has none.
func gatewayRetryEntry(retries map[string]gatewayRateLimitedRetry, lane string) *gatewayRateLimitedRetry {
	if gr, ok := retries[lane]; ok {
		return &gr
	}
	return nil
}

// gatewayRetryDueIn consults a loaded map: the lane's window is due AND its
// streak is below the cap.
func gatewayRetryDueIn(retries map[string]gatewayRateLimitedRetry, lane string, now time.Time) bool {
	gr, ok := retries[lane]
	return ok && gatewayRetryDue(gr, now)
}

// loadGatewayRateLimitedRetries examines terminal history before matching the
// marker. Compare parsed instants, not SQLite text or millisecond timestamps:
// deployed stores contain offsets and fractional timestamps. An unorderable
// terminal quarantines that lane to ordinary cadence.
func loadGatewayRateLimitedRetries(db *sql.DB) map[string]gatewayRateLimitedRetry {
	out := make(map[string]gatewayRateLimitedRetry)
	if db == nil {
		return out
	}
	// Only lanes with a gateway deferral can possibly produce an entry. Still
	// inspect every terminal row in those lanes, including malformed stamps.
	rows, err := db.Query(`SELECT t.project_name, t.completed_at,
       CASE WHEN t.status='deferred' AND substr(COALESCE(t.error,''),1,length(?))=? THEN 1 ELSE 0 END
 FROM ticks t JOIN projects p ON p.name=t.project_name
 WHERE p.enabled=1 AND t.status IN ('completed','failed','timeout','aborted','deferred')
 AND t.project_name IN (SELECT candidate.project_name FROM ticks candidate
   WHERE candidate.status='deferred' AND substr(COALESCE(candidate.error,''),1,length(?))=?)`,
		gatewayRateLimitedMarker, gatewayRateLimitedMarker, gatewayRateLimitedMarker, gatewayRateLimitedMarker)
	if err != nil {
		log.Printf("GATEWAY-RETRY: lookup failed: %v", err)
		return out
	}
	defer rows.Close()
	type terminal struct {
		at       time.Time
		gateway  bool
		conflict bool
	}
	history := make(map[string][]terminal)
	unknown := make(map[string]bool)
	for rows.Next() {
		var lane string
		var stamp sql.NullString
		var gateway int
		var h terminal
		if err := rows.Scan(&lane, &stamp, &gateway); err != nil {
			return map[string]gatewayRateLimitedRetry{}
		}
		if !stamp.Valid {
			unknown[lane] = true
			continue
		}
		var parseErr error
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999"} {
			h.at, parseErr = time.Parse(layout, stamp.String)
			if parseErr == nil {
				break
			}
		}
		if parseErr != nil {
			unknown[lane] = true
			continue
		}
		h.gateway = gateway != 0
		list := history[lane]
		i := 0
		for i < len(list) && list[i].at.After(h.at) {
			i++
		}
		if i < len(list) && list[i].at.Equal(h.at) {
			// Equal completion instants do not establish attempt order, even
			// when both rows have the same classification.
			list[i].conflict = true
		} else if i < GatewayRateLimitedRetryCap {
			list = append(list, terminal{})
			copy(list[i+1:], list[i:])
			list[i] = h
			if len(list) > GatewayRateLimitedRetryCap {
				list = list[:GatewayRateLimitedRetryCap]
			}
		}
		history[lane] = list
	}
	if err := rows.Err(); err != nil {
		return map[string]gatewayRateLimitedRetry{}
	}
	for lane, list := range history {
		if unknown[lane] {
			continue
		}
		streak := 0
		ambiguous := false
		for _, h := range list {
			if h.conflict {
				ambiguous = true
				break
			}
			if !h.gateway {
				break
			}
			streak++
			if streak >= GatewayRateLimitedRetryCap {
				break
			}
		}
		if !ambiguous && streak > 0 {
			out[lane] = gatewayRateLimitedRetry{DueAt: gatewayRateLimitedDueAt(list[0].at, lane), Streak: streak}
		}
	}
	return out
}
