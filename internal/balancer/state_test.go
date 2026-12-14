package balancer

import (
	"errors"
	"testing"
	"time"

	"github.com/duanzhenyu/cpa-codex-weight-balancer/internal/quota"
)

func pol() Policy { return DefaultPolicy() }

func obsOK(weekly, five quota.Window) Observation {
	return Observation{Snapshot: snap(weekly, five)}
}

// warm drives an account through warmup with a healthy observation.
func warm(t *testing.T, p Policy, o Observation) Account {
	t.Helper()
	var a Account
	for range p.Warmup {
		a = p.Step(a, o, now)
	}
	return a
}

func TestDefaultPolicy(t *testing.T) {
	p := pol()
	if p.Warmup != DefaultWarmup || p.Freshness != DefaultFreshness || p.Quantizer.Q != DefaultQ {
		t.Fatalf("defaults not applied: %+v", p)
	}
}

func TestWarmupWithholdsWeight(t *testing.T) {
	p := pol()
	o := obsOK(win(500, 7*24*time.Hour), win(50, 3*time.Hour))
	a := p.Step(Account{}, o, now)
	if a.State != StatePending {
		t.Fatalf("first probe must stay pending, got %v", a.State)
	}
	if a.OKStreak != 1 {
		t.Fatalf("streak %d, want 1", a.OKStreak)
	}
	a = p.Step(a, o, now)
	if a.State != StateActive {
		t.Fatalf("after warmup want active, got %v", a.State)
	}
	if a.Weight <= p.Quantizer.MinWeight {
		t.Fatalf("weight %d, want a healthy positive weight", a.Weight)
	}
}

func TestActiveWeightTracksBucket(t *testing.T) {
	p := pol()
	a := warm(t, p, obsOK(win(500, 7*24*time.Hour), win(50, 3*time.Hour)))
	if !a.Bucket.Set || a.Weight != p.Quantizer.Weight(a.Bucket.Index) {
		t.Fatalf("weight %d does not match bucket %+v", a.Weight, a.Bucket)
	}
}

func TestDrainingWhenRateSaturatesLow(t *testing.T) {
	p := pol()
	// A sliver of quota against a week-long window saturates at MinWeight.
	a := warm(t, p, obsOK(win(1e-9, 7*24*time.Hour), win(1e-9, 4*time.Hour)))
	if a.State != StateDraining {
		t.Fatalf("got %v, want draining", a.State)
	}
	if a.Weight != p.Quantizer.MinWeight {
		t.Fatalf("weight %d, want %d", a.Weight, p.Quantizer.MinWeight)
	}
}

func TestUnpriceableSnapshotKeepsBucketAndWeight(t *testing.T) {
	p := pol()
	good := healthy("a", now)
	before := warm(t, p, good)
	spent := good
	spent.Snapshot.FiveHour.Remaining = 0
	a := p.Step(before, spent, now)
	if a.State != StatePending || a.Weight != before.Weight || a.Bucket != before.Bucket {
		t.Fatalf("spent probe changed the price: %+v -> %+v", before, a)
	}
	if a = p.Step(a, good, now); a.State != StateActive || a.Weight != before.Weight {
		t.Fatalf("ordinary healthy cycle did not price the account: %+v", a)
	}
}

func TestProbeFailureFreezesWeight(t *testing.T) {
	p := pol()
	a := warm(t, p, obsOK(win(500, 7*24*time.Hour), win(50, 3*time.Hour)))
	before := a
	a = p.Step(a, Observation{Err: errors.New("probe failed")}, now.Add(time.Minute))
	if a.Weight != before.Weight || a.Bucket != before.Bucket || a.State != StatePending {
		t.Fatalf("failure must freeze the weight: %+v -> %+v", before, a)
	}
	if a.OKStreak != 0 {
		t.Fatalf("streak %d, want reset to 0", a.OKStreak)
	}
	if a.Stale {
		t.Fatal("inside the freshness window the weight is not stale yet")
	}
}

func TestFrozenWeightGoesStaleButIsNeverZeroed(t *testing.T) {
	p := pol()
	a := warm(t, p, obsOK(win(500, 7*24*time.Hour), win(50, 3*time.Hour)))
	before := a
	a = p.Step(a, Observation{Err: errors.New("probe failed")}, now.Add(p.Freshness+time.Minute))
	if !a.Stale {
		t.Fatal("want Stale past the freshness TTL")
	}
	if a.Weight != before.Weight {
		t.Fatalf("weight %d changed to %d; a transient outage must not evict the account",
			before.Weight, a.Weight)
	}
}

func TestStaleSnapshotIsTreatedAsFailure(t *testing.T) {
	p := pol()
	a := warm(t, p, obsOK(win(500, 7*24*time.Hour), win(50, 3*time.Hour)))
	before := a
	// Weekly window already rolled over: Remaining belongs to the old window.
	// It must never be clamped to TFloor and reused as urgency.
	a = p.Step(a, obsOK(win(500, -time.Minute), win(50, 3*time.Hour)), now)
	if a.Weight != before.Weight || a.Bucket != before.Bucket {
		t.Fatalf("stale snapshot must freeze, not re-price: %+v -> %+v", before, a)
	}
	if a.OKStreak != 0 {
		t.Fatalf("streak %d, want 0", a.OKStreak)
	}
}

func TestHysteresisKeepsWeightByteIdentical(t *testing.T) {
	p := pol()
	a := warm(t, p, obsOK(win(500, 7*24*time.Hour), win(50, 3*time.Hour)))
	// A small drift inside the dead band must not move the weight, so the
	// host's smooth-WRR accumulator is not wiped (doc §5.4 constraint 1).
	b := p.Step(a, obsOK(win(497, 7*24*time.Hour-30*time.Minute), win(49, 2*time.Hour)), now)
	if b.Weight != a.Weight || b.Bucket != a.Bucket {
		t.Fatalf("drift moved the weight %d -> %d", a.Weight, b.Weight)
	}
}
