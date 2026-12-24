package main

import (
	"bytes"
	"testing"
	"time"
)

func TestPercentileIsAMeasuredValue(t *testing.T) {
	v := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	for p, want := range map[float64]float64{50: 5, 95: 10, 99: 10, 1: 1} {
		if got := percentile(v, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
}

func TestRoundingNeverFlattersAFR(t *testing.T) {
	if got := spreadMS([]float64{1.001, 2.001, 3, 4.119}); got != "3.00 (1.01 to 4.12)" {
		t.Errorf("latency: %s", got)
	}
	if got := spreadRPS([]float64{100.9, 200.9, 300.9, 400.9}); got != "200 (100 to 400)" {
		t.Errorf("throughput: %s", got)
	}
}

func TestRequestsDiffer(t *testing.T) {
	if bytes.Equal(requestBody(1), requestBody(2)) {
		t.Error("two requests are the same")
	}
	if len(requestBody(1)) != len(requestBody(99999)) {
		t.Error("the size of a request depends on its number")
	}
}

func TestClockIsFineGrained(t *testing.T) {
	best := time.Hour
	for range 1000 {
		start := now()
		for since(start) == 0 {
		}
		best = min(best, since(start))
	}
	if best > 50*time.Microsecond {
		t.Errorf("the clock advances in steps of %v", best)
	}
}
