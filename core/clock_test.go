package core

import (
	"math"
	"testing"
)

func TestClockFilterConvergesWithDrift(t *testing.T) {
	f := NewClockFilter(DefaultClockConfig())

	const trueOffset = 1000.0
	const drift = 0.00005 // 50 ppm
	const stepUS = int64(10_000)

	for i := 0; i < 200; i++ {
		local := stepUS * int64(i)
		noise := 20.0 * math.Sin(float64(i)*0.7)
		measurement := int64(trueOffset + drift*float64(local) + noise)
		if !f.Update(measurement, 200, local) {
			t.Fatalf("sample %d rejected", i)
		}
	}

	err := f.ErrorUS()
	if err > 200 {
		t.Fatalf("offset uncertainty too large: %d us", err)
	}

	local := stepUS * 199
	expected := local + int64(trueOffset+drift*float64(local))
	got := f.ServerTime(local)
	if diff := got - expected; diff < -150 || diff > 150 {
		t.Fatalf("server time error %d us (got %d expected %d)", diff, got, expected)
	}
	if got := f.ClientTime(expected); math.Abs(float64(got-local)) > 150 {
		t.Fatalf("inverse transform error: got %d expected %d", got, local)
	}
	if ppm := f.DriftPPM(); math.Abs(ppm-50) > 10 {
		t.Fatalf("drift estimate %f ppm, expected ~50", ppm)
	}
}

func TestClockFilterRejectsNonMonotonicSamples(t *testing.T) {
	f := NewClockFilter(DefaultClockConfig())
	if !f.Update(1000, 100, 100) {
		t.Fatal("first sample rejected")
	}
	if f.Update(1100, 100, 100) {
		t.Fatal("duplicate timestamp accepted")
	}
	if !f.Update(1200, 0, 200) {
		t.Fatal("zero max_error should be floored to 1us, not rejected")
	}
}

func TestClockFilterReset(t *testing.T) {
	f := NewClockFilter(DefaultClockConfig())
	f.Update(5000, 100, 100)
	f.Reset()
	if !f.Update(9000, 100, 200) {
		t.Fatal("sample after reset rejected")
	}
	if got := f.ServerTime(200); got != 9200 {
		t.Fatalf("unexpected baseline after reset: %d", got)
	}
}
