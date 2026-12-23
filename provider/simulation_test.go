//go:debug randseednop=0

package provider

import (
	"flag"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	log "github.com/sirupsen/logrus"
)

// The simulation plays random histories of clusters, people and a zone, and judges
// what is left at the end. It runs this package as it is, with ExternalDNS's own
// planner and TXT registry and the real Porkbun client, on a fake clock:
//
//	simulation_random_test.go  makes up the histories
//	simulation_history_test.go plays one, and judges it
//	simulation_cluster_test.go is a cluster with ExternalDNS
//	simulation_porkbun_test.go is Porkbun, with everything that can go wrong there
//
// What it accepts, and why, is written where it is accepted: look for "Accepted".
//
// go test plays the same few histories of each kind every time. To play new ones,
// or to look at one again:
//
//	go test ./provider -run TestSimulation -sim.seconds 60 -sim.from $RANDOM
//	go test ./provider -run 'TestSimulation/^people$' -sim.seed 4711 -v
var (
	simSeconds = flag.Int("sim.seconds", 0, "play new histories of each kind for this long, instead of the usual few")
	simFrom    = flag.Int64("sim.from", 1, "the seed to start from")
	simSeed    = flag.Int64("sim.seed", 0, "play only the history with this seed, and print it")
)

// simHistories is how many histories of each kind go test plays.
var simHistories int64 = 25

func TestSimulation(t *testing.T) {
	level := log.GetLevel()
	log.SetLevel(log.PanicLevel)
	t.Cleanup(func() { log.SetLevel(level) })

	// One after the other: a history can only be repeated if no other one draws
	// from the same source of random numbers.
	for _, kind := range simKinds {
		t.Run(kind.name, func(t *testing.T) {
			if *simSeed != 0 {
				h := makeUp(*simSeed, kind.options)
				problems, log := h.play(t)
				t.Logf("%s\n%s", h, strings.Join(log, "\n"))
				if len(problems) > 0 {
					t.Error(strings.Join(problems, "\n"))
				}
				return
			}
			stop := time.Now().Add(time.Duration(*simSeconds) * time.Second)
			played := int64(0)
			for ; *simSeconds > 0 && time.Now().Before(stop) || *simSeconds == 0 && played < simHistories; played++ {
				h := makeUp(*simFrom+played, kind.options)
				if problems, _ := h.play(t); len(problems) > 0 {
					smaller := h.shrunk(t)
					problemsLeft, log := smaller.play(t)
					t.Fatalf("seed %d ends wrong:\n%s\n\nThe same with everything left out that is not needed for it:\n%s%s\n\n%s\n\nThe whole history: go test ./provider -run 'TestSimulation/^%s$' -sim.seed %d -v",
						h.seed, strings.Join(problems, "\n"), smaller, strings.Join(log, "\n"), strings.Join(problemsLeft, "\n"), strings.ReplaceAll(kind.name, " ", "_"), h.seed)
				}
			}
			t.Logf("%d histories, from seed %d", played, *simFrom)
		})
	}
}

// play runs a history on a fake clock, so that hours take milliseconds.
func (h history) play(t *testing.T) (problems, log []string) {
	t.Helper()
	synctest.Test(t, func(*testing.T) {
		rand.Seed(h.seed) //nolint:staticcheck // the client's backoff draws from the global source
		problems, log = h.run()
		time.Sleep(10 * time.Minute) // until the last timer has gone off
	})
	return problems, log
}

// shrunk leaves out whatever is not needed for the history to end wrong.
func (h history) shrunk(t *testing.T) history {
	stop := time.Now().Add(20 * time.Second)
	for again := true; again; {
		again = false
		for _, smaller := range h.smaller() {
			if time.Now().After(stop) {
				return h
			}
			if problems, _ := smaller.play(t); len(problems) > 0 {
				h, again = smaller, true
				break
			}
		}
	}
	return h
}

// smaller returns copies of the history that each lack one thing.
func (h history) smaller() []history {
	var out []history
	for i := range h.steps {
		for _, keepWishes := range []bool{true, false} {
			c := h
			c.steps = slices.Clone(h.steps)
			if keepWishes && i+1 < len(c.steps) && c.steps[i+1].cluster == c.steps[i].cluster {
				wishes := maps.Clone(c.steps[i].wishes)
				maps.Copy(wishes, c.steps[i+1].wishes)
				c.steps[i+1].wishes = wishes
			}
			c.steps = slices.Delete(c.steps, i, i+1)
			out = append(out, c)
		}
	}
	for i := range h.seeded {
		c := h
		c.seeded = slices.Delete(slices.Clone(h.seeded), i, i+1)
		out = append(out, c)
	}
	step := func(i int, change func(s *simStep)) {
		c := h
		c.steps = slices.Clone(h.steps)
		change(&c.steps[i])
		out = append(out, c)
	}
	for i, s := range h.steps {
		for name := range s.wishes {
			step(i, func(s *simStep) { s.wishes = maps.Clone(s.wishes); delete(s.wishes, name) })
		}
		for n := range s.readFaults {
			step(i, func(s *simStep) { s.readFaults = maps.Clone(s.readFaults); delete(s.readFaults, n) })
		}
		for n := range s.writeFaults {
			step(i, func(s *simStep) { s.writeFaults = maps.Clone(s.writeFaults); delete(s.writeFaults, n) })
		}
		if len(s.before) > 0 {
			step(i, func(s *simStep) { s.before = nil })
		}
		if len(s.between) > 0 {
			step(i, func(s *simStep) { s.between = nil })
		}
		if len(s.after) > 0 {
			step(i, func(s *simStep) { s.after = nil })
		}
		if s.probes || s.pause+s.deadline > 0 {
			step(i, func(s *simStep) { s.probes, s.pause, s.deadline = false, 0, 0 })
		}
		if s.stopAt+s.killAt > 0 || s.restart {
			step(i, func(s *simStep) { s.stopAt, s.killAt, s.restart = 0, 0, false })
		}
		if s.gap != time.Minute {
			step(i, func(s *simStep) { s.gap = time.Minute })
		}
	}
	return out
}
