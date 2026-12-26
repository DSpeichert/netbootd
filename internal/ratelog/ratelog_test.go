package ratelog

import (
	"testing"
	"time"
)

func TestLimiter(t *testing.T) {
	l := Limiter{Interval: 50 * time.Millisecond}
	if ok, n := l.Allow(); !ok || n != 0 {
		t.Fatalf("first: %v %d", ok, n)
	}
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow(); ok {
			t.Fatal("allowed within the interval")
		}
	}
	time.Sleep(60 * time.Millisecond)
	if ok, n := l.Allow(); !ok || n != 3 {
		t.Fatalf("after the interval: %v %d, want true 3", ok, n)
	}
}
