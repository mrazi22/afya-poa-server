package clock_test

import (
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
)

func TestFakeMovesOnlyWhenTold(t *testing.T) {
	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	f := clock.NewFake(start)
	if !f.Now().Equal(start) {
		t.Fatalf("Now() = %v, want %v", f.Now(), start)
	}
	f.Advance(90 * time.Minute)
	if want := start.Add(90 * time.Minute); !f.Now().Equal(want) {
		t.Errorf("after Advance: %v, want %v", f.Now(), want)
	}
	f.Advance(-2 * time.Hour) // a clock jump backwards
	if want := start.Add(-30 * time.Minute); !f.Now().Equal(want) {
		t.Errorf("after a backward jump: %v, want %v", f.Now(), want)
	}
	f.Set(start)
	if !f.Now().Equal(start) {
		t.Errorf("after Set: %v, want %v", f.Now(), start)
	}
}

func TestSystemClockIsUTC(t *testing.T) {
	if loc := (clock.System{}).Now().Location(); loc != time.UTC {
		t.Errorf("location = %v, want UTC", loc)
	}
}
