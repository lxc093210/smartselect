package main

import (
	"testing"
	"time"
)

func TestBWAdjustment(t *testing.T) {
	if got := bwAdjustment(0, 0, false); got != -3.5 {
		t.Fatalf("unknown=%v", got)
	}
	if got := bwAdjustment(2, 0, true); got >= -2 || got < -3 {
		t.Fatalf("2Mbps=%v want about -2.6", got)
	}
	if got := bwAdjustment(40, 0, true); got != 4 {
		t.Fatalf("40Mbps=%v want capped 4", got)
	}
	if got := bwAdjustment(40, BWDecaySec, true); got != -3.5 {
		t.Fatalf("stale=%v", got)
	}
}

func TestHistShrinkColdStart(t *testing.T) {
	if got := histShrink(100, 1); got > 78 {
		t.Fatalf("cold shrink=%v", got)
	}
	if got := histShrink(90, 100); got < 88 {
		t.Fatalf("mature=%v", got)
	}
}

func TestEndpointScoreSingleTimeout(t *testing.T) {
	good, ok := endpointScore([]int{60, 65, 70}, 0)
	if !ok {
		t.Fatal("not ok")
	}
	oneTimeout, ok := endpointScore([]int{60, 65}, 1)
	if !ok {
		t.Fatal("not ok")
	}
	if good-oneTimeout > 16 {
		t.Fatalf("single timeout penalty too large: good=%v timeout=%v", good, oneTimeout)
	}
}

func TestCrossHourInherit(t *testing.T) {
	e := newEngine()
	e.history["19"] = map[string]*HistRec{"n": {EMA: 90, Samples: 40, TS: time.Now().Unix()}}
	_, _, samples := e.updateAndBlendLocked("n", 80, "20", true)
	if samples != 21 {
		t.Fatalf("inherit samples=%d want 21", samples)
	}
}
