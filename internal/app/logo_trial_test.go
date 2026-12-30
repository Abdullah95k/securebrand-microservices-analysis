package app

import (
	"testing"
	"time"
)

func TestLogoTrialRests(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse("15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		from, to int
		at       string
		want     time.Duration
	}{
		{210, 540, "03:29", 0},
		{210, 540, "03:30", 330 * time.Minute},
		{210, 540, "08:59", time.Minute},
		{210, 540, "09:00", 0},
		{0, 0, "03:30", 0},
		{1380, 60, "23:30", 90 * time.Minute},
		{1380, 60, "00:30", 30 * time.Minute},
		{1380, 60, "12:00", 0},
	} {
		if got := (LogoTrial{QuietFrom: c.from, QuietTo: c.to}).rest(at(c.at)); got != c.want {
			t.Errorf("at %s, quiet %d to %d: rests %s, want %s", c.at, c.from, c.to, got, c.want)
		}
	}
}
