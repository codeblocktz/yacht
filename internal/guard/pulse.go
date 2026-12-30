package guard

import (
	"bytes"
	"context"
	"log/slog"
	"runtime/pprof"
	"strings"
	"sync"
	"time"
)

// grace is how much longer than it said a job may be silent before it is
// taken for stuck: what its slowest record may take, and then some.
const grace = 15 * time.Minute

// Stuck is a loop that has not said it is alive for longer than it should.
type Stuck struct {
	Job string
	// Silent is how long since it last did.
	Silent time.Duration
}

// pulse is what is kept of one loop: when it last said it was alive, and which
// of its records are held back. A goroutine cannot be stopped from outside, so
// a job that hangs is reported and not restarted: that takes a restart of the
// process.
type pulse struct {
	g     Guard
	ctx   context.Context
	job   string
	grace time.Duration
	holds holds

	mu     sync.Mutex
	timer  *time.Timer
	last   time.Time
	within time.Duration
	stuck  bool
	// waiting is false before the job first says it is alive, and while it
	// waits to be started again.
	waiting bool
}

type pulseKey struct{}

// Alive says the loop ctx came from is working, and will say so again within
// every, near enough. A loop calls it at the top of each pass; one that goes
// quiet much longer than that is reported as stuck. It does nothing in work
// no Loop runs.
func Alive(ctx context.Context, every time.Duration) {
	if p, ok := ctx.Value(pulseKey{}).(*pulse); ok {
		p.beat(every)
	}
}

// still is Alive for as long again as was last said: one record of a long
// pass is done with.
func still(ctx context.Context) {
	if p, ok := ctx.Value(pulseKey{}).(*pulse); ok {
		p.beat(0)
	}
}

func (p *pulse) beat(every time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if every <= 0 {
		if !p.waiting {
			return
		}
	} else {
		p.within = every + p.grace
	}
	if p.stuck {
		p.stuck = false
		p.g.log().Warn("background work is moving again", slog.String("job", p.job),
			slog.Duration("silent", time.Since(p.last).Round(time.Second)))
	}
	p.last, p.waiting = time.Now(), true
	if p.timer == nil {
		p.timer = time.AfterFunc(p.within, p.check)
		return
	}
	p.timer.Reset(p.within)
}

// rest is the job having ended, or waiting to be started again.
func (p *pulse) rest() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.waiting, p.stuck = false, false
	if p.timer != nil {
		p.timer.Stop()
	}
}

// check runs when the job has been silent too long, and again each time it
// has been for as long once more.
func (p *pulse) check() {
	p.mu.Lock()
	silent := time.Since(p.last)
	// It may have said it was alive as the timer fired.
	if !p.waiting || silent < p.within || p.ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	p.stuck = true
	p.timer.Reset(p.within)
	p.mu.Unlock()

	log := p.g.log()
	log.Error("background work is stuck", slog.String("job", p.job),
		slog.Duration("silent", silent.Round(time.Second)), slog.String("stack", stacks(p.job)))
	if p.g.OnStuck == nil {
		return
	}
	defer func() {
		if v := recover(); v != nil {
			log.Error("telling of a stuck job panicked", slog.String("job", p.job), slog.Any("panic", v))
		}
	}()
	p.g.OnStuck(Stuck{Job: p.job, Silent: silent})
}

// jobLabel marks a loop's goroutine, and those it starts, in a profile.
const jobLabel = "job"

// loopFrame is in the stack of the loop's own goroutine, and of none it started.
const loopFrame = "guard.Guard.Loop"

// stacks is where the job's goroutines are: what a stuck one is waiting for. The
// loop's own is first, since the rest, the deploys it started among them, may
// be more than is kept.
func stacks(job string) string {
	var all bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&all, 1); err != nil {
		return err.Error()
	}
	var own, out []string
	for _, g := range strings.Split(all.String(), "\n\n") {
		switch {
		case !strings.Contains(g, `"`+jobLabel+`":"`+job+`"`):
		case strings.Contains(g, loopFrame):
			own = append(own, g)
		default:
			out = append(out, g)
		}
	}
	const most = 16 << 10
	s := strings.Join(append(own, out...), "\n\n")
	return s[:min(len(s), most)]
}
