package agent

import (
	"errors"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestTracker drives the tracker from orphan_test.go's fakeClock, so the
// backoff and window boundaries are asserted exactly rather than slept through.
func newTestTracker() (*recoveryTracker, *fakeClock) {
	clk := &fakeClock{now: time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)}
	return &recoveryTracker{
		clock:          clk,
		entries:        map[recoveryKey]*recoveryEntry{},
		transientSince: map[recoveryKey]time.Time{},
	}, clk
}

func testKey() recoveryKey {
	return recoveryKey{Namespace: "default", Name: "guestbook", UID: "uid-1", Generation: 7}
}

// The first failure is acted on immediately: waiting a backoff before the very
// first attempt would add latency to every recovery for no benefit.
func TestRecoveryActsOnTheFirstFailureImmediately(t *testing.T) {
	tr, _ := newTestTracker()

	assert.Equal(t, recoveryAttempt, tr.next(testKey()))
	assert.Equal(t, 1, tr.attempts(testKey()))
}

// An attempt is counted when the action starts, so an action that reports
// success and then crashes still consumes one. Without this a container that
// starts and immediately dies would be restarted forever.
func TestRecoveryBacksOffBetweenAttempts(t *testing.T) {
	tr, clk := newTestTracker()
	key := testKey()

	require.Equal(t, recoveryAttempt, tr.next(key))

	// Still inside the 5s backoff for the second attempt.
	clk.advance(4 * time.Second)
	assert.Equal(t, recoveryWait, tr.next(key))
	assert.Equal(t, 1, tr.attempts(key), "waiting must not consume an attempt")

	clk.advance(2 * time.Second) // now 6s since attempt 1
	assert.Equal(t, recoveryAttempt, tr.next(key))
	assert.Equal(t, 2, tr.attempts(key))

	// Third attempt waits the longer 10s backoff.
	clk.advance(9 * time.Second)
	assert.Equal(t, recoveryWait, tr.next(key))
	clk.advance(2 * time.Second)
	assert.Equal(t, recoveryAttempt, tr.next(key))
	assert.Equal(t, 3, tr.attempts(key))
}

// After the final attempt the tracker waits the verification timeout before
// giving up, so a container that is slow to come up is not declared a failure
// while it is still starting.
func TestRecoveryExhaustsOnlyAfterTheVerificationTimeout(t *testing.T) {
	tr, clk := newTestTracker()
	key := testKey()

	// Burn all three attempts.
	require.Equal(t, recoveryAttempt, tr.next(key))
	clk.advance(recoveryBackoff[0])
	require.Equal(t, recoveryAttempt, tr.next(key))
	clk.advance(recoveryBackoff[1])
	require.Equal(t, recoveryAttempt, tr.next(key))
	require.Equal(t, maxRecoveryAttempts, tr.attempts(key))

	clk.advance(recoveryVerifyTimeout - time.Second)
	assert.Equal(t, recoveryWait, tr.next(key), "still verifying the final attempt")

	clk.advance(2 * time.Second)
	assert.Equal(t, recoveryExhausted, tr.next(key))
}

// Exhaustion is stable: once reported it keeps reporting, rather than starting
// a fourth attempt or oscillating.
func TestRecoveryStaysExhausted(t *testing.T) {
	tr, clk := newTestTracker()
	key := testKey()

	for i := 0; i < maxRecoveryAttempts; i++ {
		require.Equal(t, recoveryAttempt, tr.next(key))
		if i < len(recoveryBackoff) {
			clk.advance(recoveryBackoff[i])
		}
	}
	clk.advance(recoveryVerifyTimeout)

	assert.Equal(t, recoveryExhausted, tr.next(key))
	clk.advance(time.Minute)
	assert.Equal(t, recoveryExhausted, tr.next(key))
	assert.Equal(t, maxRecoveryAttempts, tr.attempts(key))
}

// Seeing the Project running closes the incident. The budget bounds one
// unresolved failure, so a Project that is recovered and then fails again
// hours later must not be charged for the recovery that already worked.
func TestRecoveryHealthyObservationClearsTheAttemptCount(t *testing.T) {
	tr, _ := newTestTracker()
	key := testKey()

	require.Equal(t, recoveryAttempt, tr.next(key))
	require.Equal(t, 1, tr.attempts(key))

	tr.observeHealthy(key)
	assert.Equal(t, 0, tr.attempts(key), "a verified recovery closes the incident")

	assert.Equal(t, recoveryAttempt, tr.next(key), "the next failure is a new incident")
	assert.Equal(t, 1, tr.attempts(key))
}

// Only an actual healthy observation resets. A container that never comes
// back is one incident however long it runs for, and still exhausts: this is
// the protection the per-incident budget must not give away.
func TestRecoveryWithoutAHealthyObservationKeepsAccumulating(t *testing.T) {
	tr, clk := newTestTracker()
	key := testKey()

	for i := 1; i <= maxRecoveryAttempts; i++ {
		require.Equal(t, recoveryAttempt, tr.next(key), "attempt %d", i)
		require.Equal(t, i, tr.attempts(key))
		if i < len(recoveryBackoff)+1 {
			clk.advance(defaultPollInterval)
		}
	}

	clk.advance(recoveryVerifyTimeout)
	assert.Equal(t, recoveryExhausted, tr.next(key))
}

// observeHealthy is called on every healthy poll, including for Projects that
// have never failed. It must not panic or resurrect an entry for them.
func TestRecoveryHealthyObservationWithoutAnEntryIsANoOp(t *testing.T) {
	tr, _ := newTestTracker()
	key := testKey()

	tr.observeHealthy(key)
	tr.observeHealthy(key)

	assert.Equal(t, 0, tr.attempts(key))
	assert.Empty(t, tr.entries, "a healthy Project needs no entry at all")
}

// A Project reassigned away and back, or deleted and recreated under the same
// name, is a different grant of ownership and must not inherit the attempt
// count that made the previous one give up.
func TestRecoveryKeyDistinguishesGenerationAndUID(t *testing.T) {
	tr, _ := newTestTracker()

	gen7 := testKey()
	gen8 := testKey()
	gen8.Generation = 8
	recreated := testKey()
	recreated.UID = "uid-2"

	require.Equal(t, recoveryAttempt, tr.next(gen7))
	assert.Equal(t, 1, tr.attempts(gen7))
	assert.Equal(t, 0, tr.attempts(gen8), "a new generation starts clean")
	assert.Equal(t, 0, tr.attempts(recreated), "a new UID starts clean")
}

// retain is called with the complete ownership snapshot, so anything absent
// from it belongs to a Project this node no longer runs.
func TestRecoveryRetainDropsProjectsThatLeft(t *testing.T) {
	tr, _ := newTestTracker()

	stays := testKey()
	goes := testKey()
	goes.Name = "other"

	require.Equal(t, recoveryAttempt, tr.next(stays))
	require.Equal(t, recoveryAttempt, tr.next(goes))

	tr.retain(map[recoveryKey]struct{}{stays: {}})

	assert.Equal(t, 1, tr.attempts(stays))
	assert.Equal(t, 0, tr.attempts(goes))
}

func TestKeyForProjectUsesTheFullIdentity(t *testing.T) {
	p := &v1.Project{}
	p.Namespace = "default"
	p.Name = "guestbook"
	p.UID = "uid-1"
	p.Status.AssignmentGeneration = 7

	assert.Equal(t, testKey(), keyForProject(p))
}

// Only faults with a safe narrow operation are recovered. Paused and
// unrecognised states are reported for a human instead, and must not consume
// an attempt on the way.
func TestRecoverableExcludesPausedAndUnknown(t *testing.T) {
	assert.True(t, recoverable([]serviceState{{Health: healthStartable}}))
	assert.True(t, recoverable([]serviceState{{Health: healthNeedsRecreate}}))

	assert.False(t, recoverable([]serviceState{{Health: healthPaused}}))
	assert.False(t, recoverable([]serviceState{{Health: healthUnknown}}))
	assert.False(t, recoverable([]serviceState{
		{Health: healthStartable},
		{Health: healthPaused},
	}), "one unrecoverable fault makes the whole Project unrecoverable")
	assert.False(t, recoverable(nil))
}

// A recovery attempt names exactly the services that are broken, so the
// runtime has no licence to touch a healthy one.
func TestServiceNamesListsOnlyTheFaultyServices(t *testing.T) {
	bad := []serviceState{
		{Service: "web", Health: healthStartable},
		{Service: "db", Health: healthNeedsRecreate},
	}

	assert.Equal(t, []string{"web", "db"}, serviceNames(bad))
}

// The backoffs are minimums evaluated on the poll, so the timeline an operator
// sees is set by the 10s poll interval, not by the backoff values alone:
// attempts at 0s, 10s and 20s, exhaustion at 50s. The ticket documents this
// timeline; this test is what keeps the two in step.
func TestRecoveryTimelineOnTheTenSecondPoll(t *testing.T) {
	tr, clk := newTestTracker()
	key := testKey()

	var attemptsAt []time.Duration
	exhaustedAt := time.Duration(-1)
	for elapsed := time.Duration(0); elapsed <= 2*time.Minute; elapsed += defaultPollInterval {
		switch tr.next(key) {
		case recoveryAttempt:
			attemptsAt = append(attemptsAt, elapsed)
		case recoveryExhausted:
			if exhaustedAt < 0 {
				exhaustedAt = elapsed
			}
		}
		clk.advance(defaultPollInterval)
	}

	assert.Equal(t, []time.Duration{0, 10 * time.Second, 20 * time.Second}, attemptsAt)
	assert.Equal(t, 50*time.Second, exhaustedAt)
}

// Two backoffs for three attempts: nothing is scheduled after the final one
// except the verification wait.
func TestRecoveryHasABackoffBetweenAttemptsOnly(t *testing.T) {
	assert.Len(t, recoveryBackoff, maxRecoveryAttempts-1)
	assert.Equal(t, 5*time.Second, recoveryBackoff[0])
	assert.Equal(t, 10*time.Second, recoveryBackoff[1])
}

// A recovery check that errors does not use up one of the restart attempts.
func TestRecoveryPreflightErrorsPreserveRestartBudget(t *testing.T) {
	p := gateProject()
	h := newIncidentHarness(t)
	h.states = webContainer("exited", 1)
	h.runtime.preflightErr = errors.New("docker daemon temporarily unavailable")

	// Failed checks never reach the restart operation, even across enough
	// polls to exhaust a budget if they were incorrectly counted as attempts.
	for i := 0; i < maxRecoveryAttempts; i++ {
		h.poll(t, p)
	}
	h.clock.advance(recoveryVerifyTimeout)
	require.Equal(t, maxRecoveryAttempts, h.runtime.preflights)
	require.Zero(t, h.runtime.recoveries)
	require.Empty(t, h.server.updates)

	// Once Docker answers again, the unresolved incident still has its full
	// restart budget. Keep observing the exited container so no healthy
	// observation can reset the budget and conceal incorrect accounting.
	h.runtime.preflightErr = nil
	for attempt := 1; attempt <= maxRecoveryAttempts; attempt++ {
		h.poll(t, p)
		require.Empty(t, h.server.updates, "preflight errors must not cause premature exhaustion")
		require.Equal(t, attempt, h.runtime.recoveries,
			"restart %d must remain available after transient preflight errors", attempt)
	}
}
