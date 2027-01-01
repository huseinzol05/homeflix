package cast

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Smoothness compares the player's clock with this computer's clock and reports
// how evenly the TV plays. It does not touch the movie.
func (c *Client) Smoothness(ctx context.Context, length time.Duration) (string, error) {
	var out strings.Builder
	var all []sample
	states := map[string]int{}
	began := time.Now()
	for time.Since(began) < length {
		next := time.Now().Add(250 * time.Millisecond)
		t0 := time.Now()
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		pos, state, err := c.Position(rctx)
		cancel()
		if err != nil {
			return "", err
		}
		rtt := time.Since(t0).Seconds()
		states[state]++
		// The TV read its clock about halfway through the round trip.
		all = append(all, sample{t0.Sub(began).Seconds() + rtt/2, pos, rtt})
		time.Sleep(time.Until(next))
	}
	// Slow answers say little about the time the clock was read.
	rtts := []float64{}
	for _, s := range all {
		rtts = append(rtts, s.rtt)
	}
	sort.Float64s(rtts)
	limit := rtts[len(rtts)*3/4]
	var good []sample
	for _, s := range all {
		if s.rtt <= limit {
			good = append(good, s)
		}
	}
	if len(good) < 10 {
		return "", errors.New("too few answers from the TV")
	}
	var sx, sy, sxx, sxy float64
	n := float64(len(good))
	for _, s := range good {
		sx, sy, sxx, sxy = sx+s.wall, sy+s.media, sxx+s.wall*s.wall, sxy+s.wall*s.media
	}
	rate := (n*sxy - sx*sy) / (n*sxx - sx*sx)
	base := (sy - rate*sx) / n
	var sq, worst float64
	for _, s := range good {
		d := s.media - base - rate*s.wall
		sq += d * d
		worst = max(worst, math.Abs(d))
	}
	first, last := good[0], good[len(good)-1]
	fmt.Fprintf(&out, "position    %.1fs to %.1fs\n", first.media, last.media)
	fmt.Fprintf(&out, "states      %v\n", states)
	fmt.Fprintf(&out, "speed       %.5f (1 is real time)\n", rate)
	fmt.Fprintf(&out, "time lost   %.0f ms over %.0fs\n", 1000*((last.wall-first.wall)-(last.media-first.media)), last.wall-first.wall)
	fmt.Fprintf(&out, "lost by 5 s ")
	for at := first.wall; at+5 <= last.wall; at += 5 {
		a, b := near(good, at), near(good, at+5)
		fmt.Fprintf(&out, " %.0f", 1000*((b.wall-a.wall)-(b.media-a.media)))
	}
	fmt.Fprintln(&out, " ms")
	fmt.Fprintf(&out, "clock noise %.1f ms typical, %.1f ms worst\n", 1000*math.Sqrt(sq/n), 1000*worst)
	fmt.Fprintf(&out, "TV answers  %.0f ms median, %.0f ms slowest\n", 1000*rtts[len(rtts)/2], 1000*rtts[len(rtts)-1])
	return out.String(), nil
}

type sample struct{ wall, media, rtt float64 }

func near(all []sample, wall float64) sample {
	best := all[0]
	for _, s := range all {
		if math.Abs(s.wall-wall) < math.Abs(best.wall-wall) {
			best = s
		}
	}
	return best
}
