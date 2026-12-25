package trace

import (
	"net/netip"
	"slices"
	"testing"
	"time"
)

// replyRig drives a session's reply and report handling without sockets.
type replyRig struct {
	s    *session
	t0   time.Time
	seq  uint16
	last *Cycle
}

func newReplyRig() *replyRig {
	r := &replyRig{t0: time.Now()}
	e := &Engine{probes: make(map[probeKey]*session)}
	r.s = newSession(e, nil, Spec{Target: netip.MustParseAddr("192.0.2.1"), FirstTTL: 1, MaxTTL: 30}, func(ev Event) { r.last = ev.Cycle })
	return r
}

// send opens cycle n with one probe per TTL and returns the probes by TTL.
func (r *replyRig) send(n int, ttls ...int) map[int]*probe {
	r.s.cycles[n] = &cycleState{number: n, ttls: ttls, outstanding: len(ttls), samples: map[int]*time.Duration{}}
	out := map[int]*probe{}
	for _, ttl := range ttls {
		r.seq++
		p := &probe{key: probeKey{proto: ICMP, seq: r.seq}, ttl: ttl, cycle: n, sentAt: r.t0}
		r.s.probes[p.key] = p
		r.s.hop(ttl).sendProbe()
		out[ttl] = p
	}
	return out
}

func (r *replyRig) target(p *probe, ms int) {
	r.s.handleReply(reply{key: p.key, from: r.s.spec.Target, kind: replyFromTarget, at: r.t0.Add(time.Duration(ms) * time.Millisecond)})
}

func (r *replyRig) router(p *probe, ms int) {
	r.s.handleReply(reply{key: p.key, from: netip.MustParseAddr("10.0.0.1"), at: r.t0.Add(time.Duration(ms) * time.Millisecond)})
}

// expect reports cycle n and checks the target RTTs it carries.
func (r *replyRig) expect(t *testing.T, n int, ms ...int) {
	t.Helper()
	r.s.forceEmit(n)
	if r.last == nil || r.last.Number != n {
		t.Fatalf("cycle %d was not reported: %+v", n, r.last)
	}
	var want []time.Duration
	for _, m := range ms {
		want = append(want, time.Duration(m)*time.Millisecond)
	}
	if !slices.Equal(r.last.TargetRTTs, want) {
		t.Errorf("cycle %d target RTTs = %v, want %v", n, r.last.TargetRTTs, want)
	}
}

// An answer that arrives after its cycle was reported goes with the next.
func TestTargetRTTsLateReply(t *testing.T) {
	r := newReplyRig()
	c1 := r.send(1, 1, 2)
	r.router(c1[1], 1)
	r.expect(t, 1)
	c2 := r.send(2, 1, 2)
	r.target(c1[2], 120)
	r.expect(t, 2, 120)
	c3 := r.send(3, 1, 2)
	r.target(c2[2], 130)
	r.target(c3[2], 140)
	r.expect(t, 3, 130, 140)
}

// The route grows by a hop: the TTL the target answered at is kept for a few
// cycles, and the router answering there now is not the target.
func TestTargetRTTsRouteGrows(t *testing.T) {
	r := newReplyRig()
	r.target(r.send(1, 1, 2)[2], 50)
	r.expect(t, 1, 50)
	r.router(r.send(2, 1, 2)[2], 5)
	r.expect(t, 2)
	if r.last.ReachedAt != 2 {
		t.Fatalf("reached at %d, want 2 still: the case under test", r.last.ReachedAt)
	}
}

// The route shrinks while answers are outstanding: a router and the target
// both answer at the same TTL within one report.
func TestTargetRTTsRouteShrinks(t *testing.T) {
	r := newReplyRig()
	c1 := r.send(1, 1, 2, 3)
	r.target(c1[3], 60)
	r.expect(t, 1, 60)
	c2 := r.send(2, 1, 2, 3)
	r.router(c1[2], 5)
	r.target(c2[2], 40)
	r.expect(t, 2, 40)
}

// Probes already sent past the target are answered by it too. A cycle still
// measures it once, and the target stays at the lowest TTL it answered at, so
// it is not shown again as further hops.
func TestTargetRTTsBeyondTarget(t *testing.T) {
	r := newReplyRig()
	for n := 1; n <= 2; n++ {
		c := r.send(n, 1, 2, 3, 4)
		r.target(c[2], 100)
		r.target(c[3], 101)
		r.target(c[4], 102)
		r.expect(t, n, 100)
		if r.last.ReachedAt != 2 || len(r.last.Hops) != 2 {
			t.Errorf("cycle %d: reached at %d with %d hops, want 2 and 2", n, r.last.ReachedAt, len(r.last.Hops))
		}
	}
	if got := r.s.ttlsForCycle(); got[len(got)-1] != 2 {
		t.Errorf("next cycle probes %v, want nothing past 2", got)
	}
}

// Once the target has gone unanswered at its old TTL for long enough, a
// longer route is found again.
func TestReachedAtFollowsGrownRoute(t *testing.T) {
	r := newReplyRig()
	r.target(r.send(1, 1, 2)[2], 50)
	r.expect(t, 1, 50)
	for n := 2; n < 2+missedTargetLimit; n++ {
		r.router(r.send(n, 1, 2)[2], 5)
		r.expect(t, n)
	}
	if r.last.ReachedAt != 0 {
		t.Fatalf("reached at %d after %d misses, want 0", r.last.ReachedAt, missedTargetLimit)
	}
	n := 2 + missedTargetLimit
	c := r.send(n, 1, 2, 3, 4)
	r.router(c[2], 5)
	r.target(c[3], 60)
	r.target(c[4], 61)
	r.expect(t, n, 60)
	if r.last.ReachedAt != 3 {
		t.Errorf("reached at %d, want 3", r.last.ReachedAt)
	}
}
