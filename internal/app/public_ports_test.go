package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/codeblocktz/yacht/internal/orchestrator"
	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

// publicPortsService is a testService with the public ports range most of
// these tests share: wide enough for several apps, inside no other test's.
func publicPortsService(t *testing.T, first, last int32) (*Service, *recordingOrchestrator, *pgxpool.Pool) {
	t.Helper()
	return testService(t, Options{
		TCPProxyHost: "proxy.apps.test", PublicPortFirst: first, PublicPortLast: last,
	})
}

func publicPortApp(t *testing.T, s *Service, ctx context.Context, id, name string) {
	t.Helper()
	if _, err := createAndDeploy(t, s, ctx, id, CreateInput{
		Name: name, Image: "nginx:alpine", Replicas: 1, Port: 8080,
	}); err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
}

// An add is a contiguous range inside the install's, reaching the cluster on
// the apply it triggers; the read folds it back into one range with the
// host's address; a remove takes exactly those rows and no more.
func TestPublicPortsAreContiguousAppliedAndRemoved(t *testing.T) {
	ctx := context.Background()
	s, orch, pool := publicPortsService(t, 31100, 31199)
	id := owner(t, s, pool, "pp-life")
	publicPortApp(t, s, ctx, id, "media")

	added, err := s.AddPublicPorts(ctx, id, "media", "udp", 4)
	if err != nil {
		t.Fatalf("AddPublicPorts: %v", err)
	}
	if added.Protocol != orchestrator.PublicPortUDP || added.Count() != 4 {
		t.Fatalf("added = %+v, want 4 udp ports", added)
	}
	if added.First < 31100 || added.Last > 31199 {
		t.Errorf("added %s outside the install's 31100-31199", added)
	}
	if added.Address("proxy.apps.test") != fmt.Sprintf("proxy.apps.test:%d-%d/UDP", added.First, added.Last) {
		t.Errorf("address = %q", added.Address("proxy.apps.test"))
	}

	// The rows are one range in the networking read however they were asked for.
	n, err := s.Networking(ctx, id, "media")
	if err != nil {
		t.Fatalf("Networking: %v", err)
	}
	if !n.PublicPorts.Available || len(n.PublicPorts.Ranges) != 1 || n.PublicPorts.Ranges[0] != added {
		t.Errorf("Networking.PublicPorts = %+v, want the one range", n.PublicPorts)
	}
	// The apply carries them on the next convergence — routing is rewritten by
	// the reconciler, as the TCP proxy's is — without touching the pod template.
	if err := s.ReconcileApps(ctx); err != nil {
		t.Fatalf("ReconcileApps: %v", err)
	}
	if spec := orch.lastAppSpecFor(t, "media"); len(spec.PublicPorts) != 4 {
		t.Errorf("spec carries %d public ports, want 4", len(spec.PublicPorts))
	}

	// A second range beside the first, in the other protocol, is its own row
	// set: the same numbers may be held in TCP by the same app.
	more, err := s.AddPublicPorts(ctx, id, "media", "tcp", 2)
	if err != nil {
		t.Fatalf("AddPublicPorts tcp: %v", err)
	}
	n, _ = s.Networking(ctx, id, "media")
	if len(n.PublicPorts.Ranges) != 2 {
		t.Fatalf("ranges = %+v, want udp and tcp apart", n.PublicPorts.Ranges)
	}

	if err := s.RemovePublicPorts(ctx, id, "media", "udp", added.First, added.Last); err != nil {
		t.Fatalf("RemovePublicPorts: %v", err)
	}
	n, _ = s.Networking(ctx, id, "media")
	if len(n.PublicPorts.Ranges) != 1 || n.PublicPorts.Ranges[0] != more {
		t.Errorf("after removal ranges = %+v, want only the tcp one", n.PublicPorts.Ranges)
	}
	if err := s.ReconcileApps(ctx); err != nil {
		t.Fatalf("ReconcileApps: %v", err)
	}
	if spec := orch.lastAppSpecFor(t, "media"); len(spec.PublicPorts) != 2 {
		t.Errorf("spec carries %d public ports after removal, want 2", len(spec.PublicPorts))
	}

	// Removing what is not there is a no-op, not an error: the form can only
	// name rows the app had when the page was drawn.
	if err := s.RemovePublicPorts(ctx, id, "media", "udp", added.First, added.Last); err != nil {
		t.Errorf("removing what is already gone: %v", err)
	}
}

// Allocation is all or none: a range too small for what is asked hands out
// nothing, and a failure leaves no rows behind.
func TestPublicPortsAreAllOrNothing(t *testing.T) {
	ctx := context.Background()
	s, _, pool := publicPortsService(t, 31200, 31204) // exactly five
	id := owner(t, s, pool, "pp-full")
	publicPortApp(t, s, ctx, id, "one")
	publicPortApp(t, s, ctx, id, "two")

	if _, err := s.AddPublicPorts(ctx, id, "one", "udp", 3); err != nil {
		t.Fatalf("AddPublicPorts: %v", err)
	}
	// Two free, never contiguously three.
	if _, err := s.AddPublicPorts(ctx, id, "two", "udp", 3); !errors.Is(err, ErrNoPublicPorts) {
		t.Fatalf("a second block of three in a range of five = %v, want ErrNoPublicPorts", err)
	}
	var rows int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM public_ports WHERE app_id = (SELECT id FROM apps WHERE name = 'two' AND owner_id = $1)`, id,
	).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 0 {
		t.Errorf("the refused add left %d rows behind", rows)
	}
	// But two fit the gap that is left.
	if _, err := s.AddPublicPorts(ctx, id, "two", "udp", 2); err != nil {
		t.Errorf("the fitting add was refused: %v", err)
	}
	// And now nothing fits anywhere, however small.
	if _, err := s.AddPublicPorts(ctx, id, "two", "udp", 1); !errors.Is(err, ErrNoPublicPorts) {
		t.Errorf("one more in a full range = %v, want ErrNoPublicPorts", err)
	}
}

// One number is never two apps', in either protocol, however the adds race:
// the allocation lock makes each gap read and its inserts one decision.
func TestPublicPortsConcurrentAddsNeverCollide(t *testing.T) {
	ctx := context.Background()
	s, _, pool := publicPortsService(t, 31300, 31399)
	id := owner(t, s, pool, "pp-race")
	names := []string{"ra", "rb", "rc", "rd"}
	for _, name := range names {
		publicPortApp(t, s, ctx, id, name)
	}

	var wg sync.WaitGroup
	errs := make([]error, len(names)*2)
	for i, name := range names {
		for j, protocol := range []string{"udp", "tcp"} {
			wg.Add(1)
			go func(i, j int, name, protocol string) {
				defer wg.Done()
				_, errs[i*2+j] = s.AddPublicPorts(ctx, id, name, protocol, 4)
			}(i, j, name, protocol)
		}
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("add %d of eight in a range of a hundred: %v", i, err)
		}
	}

	// Across protocols and apps: a number another app holds in either
	// protocol is nobody else's.
	rows, err := dbgen.New(pool).ListPublicPortHolds(ctx, dbgen.ListPublicPortHoldsParams{First: 31300, Last: 31399})
	if err != nil {
		t.Fatalf("list holds: %v", err)
	}
	holder := map[int32]string{}
	for _, row := range rows {
		key := row.AppID.String()
		if who, taken := holder[row.Port]; taken && who != key {
			t.Errorf("port %d is held by two apps", row.Port)
		}
		holder[row.Port] = key
	}
	if len(rows) != 4*2*4 {
		t.Errorf("rows = %d, want 32", len(rows))
	}
}

// Concurrent adds cannot pass the quota either: the quota row is locked
// inside the allocation transaction, so the count the check read is the count
// at commit.
func TestPublicPortsConcurrentAddsNeverExceedTheQuota(t *testing.T) {
	ctx := context.Background()
	s, _, pool := publicPortsService(t, 31400, 31499)
	id := owner(t, s, pool, "pp-race-quota")
	if err := s.SetQuota(ctx, id, Quota{PublicPorts: 8}); err != nil {
		t.Fatalf("SetQuota: %v", err)
	}
	names := []string{"qa", "qb", "qc", "qd"}
	for _, name := range names {
		publicPortApp(t, s, ctx, id, name)
	}

	var wg sync.WaitGroup
	for _, name := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			// Each would fit alone; together they may not. Errors are the
			// point of the test — counted, not fatal.
			_, _ = s.AddPublicPorts(ctx, id, name, "udp", 4)
		}(name)
	}
	wg.Wait()

	held, err := dbgen.New(pool).CountPublicPorts(ctx, id)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if held > 8 {
		t.Errorf("the team holds %d public ports against a quota of 8", held)
	}
	if held == 0 {
		t.Error("nobody was given ports in a range of a hundred — the race was never exercised")
	}
}

// The quota reading in the networking answer, and the refusal once it is hit,
// are the same number enforced two ways: the form says why before anybody
// asks, and the add refuses underneath a form drawn before the last range.
func TestPublicPortsQuotaIsEnforced(t *testing.T) {
	ctx := context.Background()
	s, _, pool := publicPortsService(t, 31500, 31599)
	id := owner(t, s, pool, "pp-quota")
	publicPortApp(t, s, ctx, id, "media")

	if err := s.SetQuota(ctx, id, Quota{PublicPorts: 3}); err != nil {
		t.Fatalf("SetQuota: %v", err)
	}
	if _, err := s.AddPublicPorts(ctx, id, "media", "udp", 3); err != nil {
		t.Fatalf("AddPublicPorts within the quota: %v", err)
	}
	if _, err := s.AddPublicPorts(ctx, id, "media", "udp", 1); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("a fourth port against a quota of three = %v, want ErrQuotaExceeded", err)
	}
	n, _ := s.Networking(ctx, id, "media")
	if n.PublicPorts.Unavailable == "" {
		t.Error("the networking answer still offers ports the quota is full of")
	}

	// Existing ports survive the quota being lowered past them; adding is
	// what stops.
	if err := s.SetQuota(ctx, id, Quota{PublicPorts: 1}); err != nil {
		t.Fatalf("SetQuota lowered: %v", err)
	}
	n, _ = s.Networking(ctx, id, "media")
	if len(n.PublicPorts.Ranges) != 1 {
		t.Error("lowering the quota took ports the app already held")
	}

	// NoPublicPorts refuses them outright, whatever the number says.
	if err := s.SetQuota(ctx, id, Quota{NoPublicPorts: true}); err != nil {
		t.Fatalf("SetQuota NoPublicPorts: %v", err)
	}
	if _, err := s.AddPublicPorts(ctx, id, "media", "tcp", 1); !errors.Is(err, ErrQuotaExceeded) {
		t.Errorf("an add under NoPublicPorts = %v, want ErrQuotaExceeded", err)
	}
	if n, _ := s.Networking(ctx, id, "media"); n.PublicPorts.Unavailable == "" {
		t.Error("the networking answer offers ports the quota forbids")
	}
}

// An add is scoped to its owner in both directions: another team cannot add
// to the app — it is not theirs to name — nor remove what it holds.
func TestPublicPortsAreTheOwnersAlone(t *testing.T) {
	ctx := context.Background()
	s, _, pool := publicPortsService(t, 31600, 31699)
	id := owner(t, s, pool, "pp-own-a")
	other := owner(t, s, pool, "pp-own-b")
	publicPortApp(t, s, ctx, id, "media")

	added, err := s.AddPublicPorts(ctx, id, "media", "udp", 2)
	if err != nil {
		t.Fatalf("AddPublicPorts: %v", err)
	}
	if _, err := s.AddPublicPorts(ctx, other, "media", "udp", 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("another team adding to the app = %v, want ErrNotFound", err)
	}
	if err := s.RemovePublicPorts(ctx, other, "media", "udp", added.First, added.Last); !errors.Is(err, ErrNotFound) {
		t.Errorf("another team removing the ports = %v, want ErrNotFound", err)
	}
	n, _ := s.Networking(ctx, id, "media")
	if len(n.PublicPorts.Ranges) != 1 {
		t.Error("the other team's attempt removed ports")
	}
}

// A TCP proxy's port is a cluster node port: allocation must step around it,
// or the Service would be refused after the row was written.
func TestPublicPortsStepAroundClusterNodePorts(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{
		TCPProxyHost: "proxy.apps.test", TCPProxyPortFirst: 31700, TCPProxyPortLast: 31700,
		PublicPortFirst: 31700, PublicPortLast: 31709,
	})
	id := owner(t, s, pool, "pp-step")
	publicPortApp(t, s, ctx, id, "db")
	publicPortApp(t, s, ctx, id, "media")

	proxy, err := s.EnableTCPProxy(ctx, id, "db")
	if err != nil {
		t.Fatalf("EnableTCPProxy: %v", err)
	}
	// The noop orchestrator reports the applied proxy's port once it is
	// applied, as the cluster would: it is the one number in the public range
	// that is taken.
	if err := s.ReconcileApps(ctx); err != nil {
		t.Fatalf("ReconcileApps: %v", err)
	}
	for range 20 {
		added, err := s.AddPublicPorts(ctx, id, "media", "udp", 4)
		if err != nil {
			t.Fatalf("AddPublicPorts: %v", err)
		}
		if added.First <= proxy.Port && proxy.Port <= added.Last {
			t.Fatalf("ports %s cover the proxy's %d", added, proxy.Port)
		}
		if err := s.RemovePublicPorts(ctx, id, "media", "udp", added.First, added.Last); err != nil {
			t.Fatalf("RemovePublicPorts: %v", err)
		}
	}
}

// A lister that cannot answer fails the add: guessing would hand out a port
// the cluster then refuses, after the row exists.
func TestPublicPortsFailWhenTheClusterCannotAnswer(t *testing.T) {
	ctx := context.Background()
	s, orch, pool := publicPortsService(t, 31800, 31899)
	id := owner(t, s, pool, "pp-deaf")
	publicPortApp(t, s, ctx, id, "media")

	deaf := &deafOrchestrator{recordingOrchestrator: orch}
	s.orch = deaf
	if _, err := s.AddPublicPorts(ctx, id, "media", "udp", 2); err == nil ||
		!strings.Contains(err.Error(), "node ports") {
		t.Fatalf("an add over a unreadable cluster = %v, want it failed", err)
	}
	n, _ := s.Networking(ctx, id, "media")
	if len(n.PublicPorts.Ranges) != 0 {
		t.Error("the failed add left rows behind")
	}
}

type deafOrchestrator struct {
	*recordingOrchestrator
}

func (o *deafOrchestrator) NodePorts(context.Context) ([]int32, error) {
	return nil, errors.New("the apiserver is not answering")
}

// The feature is off until the install names a range: adds are refused with
// why, and the page says so rather than offering a form.
func TestPublicPortsAreOffWithoutARange(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{TCPProxyHost: "proxy.apps.test"})
	id := owner(t, s, pool, "pp-off")
	publicPortApp(t, s, ctx, id, "media")

	if _, err := s.AddPublicPorts(ctx, id, "media", "udp", 2); err == nil ||
		!strings.Contains(err.Error(), "does not offer public ports") {
		t.Errorf("an add on an install without the feature = %v, want refused", err)
	}
	n, err := s.Networking(ctx, id, "media")
	if err != nil {
		t.Fatalf("Networking: %v", err)
	}
	if n.PublicPorts.Available {
		t.Error("Networking offers public ports the install does not have")
	}
}

// What cannot hold ports is refused before anything is allocated. These are
// the pure readings of the app — the database checks that spend them are the
// same ones the TCP proxy makes, tested there.
func TestPublicPortAppRefusal(t *testing.T) {
	awake := App{Source: SourceImage, Replicas: 1, Port: 8080}
	if err := publicPortAppRefusal(awake); err != nil {
		t.Errorf("an ordinary app refused: %v", err)
	}

	bucket := awake
	bucket.Source = SourceBucket
	if err := publicPortAppRefusal(bucket); !errors.Is(err, ErrNoWorkload) {
		t.Errorf("a bucket = %v, want ErrNoWorkload — it is storage, nothing listens", err)
	}

	cron := awake
	cron.CronSchedule = "0 * * * *"
	if err := publicPortAppRefusal(cron); err == nil {
		t.Error("a scheduled app accepted — it is absent between runs")
	}

	asleep := awake
	asleep.Sleep.State = SleepAsleep
	if err := publicPortAppRefusal(asleep); err == nil || !strings.Contains(err.Error(), "wake") {
		t.Errorf("a sleeping app = %v, want told to wake it first", err)
	}

	waking := awake
	waking.Sleep.State = SleepWaking
	if err := publicPortAppRefusal(waking); err == nil {
		t.Error("a waking app accepted")
	}
}

// Bad input is refused before any of it is allocated.
func TestPublicPortsRefuseBadInput(t *testing.T) {
	ctx := context.Background()
	s, _, pool := publicPortsService(t, 31900, 31999)
	id := owner(t, s, pool, "pp-refuse")
	publicPortApp(t, s, ctx, id, "media")

	for _, bad := range []string{"", "sctp", "TCP/udp"} {
		if _, err := s.AddPublicPorts(ctx, id, "media", bad, 2); err == nil {
			t.Errorf("protocol %q accepted", bad)
		}
	}
	for _, count := range []int32{0, -1, 101} {
		if _, err := s.AddPublicPorts(ctx, id, "media", "udp", count); err == nil {
			t.Errorf("count %d accepted", count)
		}
	}
	if err := s.RemovePublicPorts(ctx, id, "media", "udp", 30200, 30100); err == nil {
		t.Error("a backwards range accepted")
	}
}

// publicPortRanges folds rows ordered by protocol and port into contiguous
// runs, however many times the range was added in pieces.
func TestPublicPortRangesFoldContiguousRows(t *testing.T) {
	rows := []dbgen.PublicPort{
		{Protocol: "udp", Port: 30100}, {Protocol: "udp", Port: 30101},
		{Protocol: "udp", Port: 30102},
		// A gap ends the run even within one protocol.
		{Protocol: "udp", Port: 30110},
		// The same number in the other protocol is a different socket.
		{Protocol: "tcp", Port: 30110},
		{Protocol: "tcp", Port: 30111},
	}
	// ListPublicPortsByApp orders by protocol then port; hand the rows that
	// way. tcp sorts before udp, so reorder as the query would.
	rows = []dbgen.PublicPort{rows[4], rows[5], rows[0], rows[1], rows[2], rows[3]}
	got := publicPortRanges(rows)
	if len(got) != 3 {
		t.Fatalf("ranges = %+v, want three", got)
	}
	want := []PublicPortRange{
		{Protocol: orchestrator.PublicPortTCP, First: 30110, Last: 30111},
		{Protocol: orchestrator.PublicPortUDP, First: 30100, Last: 30102},
		{Protocol: orchestrator.PublicPortUDP, First: 30110, Last: 30110},
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("range %d = %+v, want %+v", i, got[i], w)
		}
	}
}

func TestPublicPortStartsFindsEveryFittingGap(t *testing.T) {
	// Free 31000-31009 but for 31003 held by another app in tcp — which blocks
	// udp as well — and 31007 held by the same app in tcp, which does not
	// block its own udp.
	mine := dbgen.PublicPort{AppID: [16]byte{1}, Protocol: "tcp", Port: 31007}
	theirs := dbgen.PublicPort{AppID: [16]byte{2}, Protocol: "tcp", Port: 31003}
	starts := publicPortStarts(
		[]dbgen.PublicPort{mine, theirs}, mine.AppID, orchestrator.PublicPortUDP, 3, 31000, 31009, nil)
	got := map[int32]bool{}
	for _, s := range starts {
		got[s] = true
	}
	// 31000-31002 fits at 31000 only; 31004-31006 at 31004; 31005-31007 and on
	// are broken by 31003 or run out of range — but 31007 is the app's own in
	// another protocol, so 31005-31007 fits too, as does 31007-31009.
	for _, want := range []int32{31000, 31004, 31005, 31006, 31007} {
		if !got[want] {
			t.Errorf("start %d missing from %v", want, starts)
		}
	}
	for _, unwanted := range []int32{31001, 31002, 31003, 31008} {
		if got[unwanted] {
			t.Errorf("start %d fits no block of three but is offered", unwanted)
		}
	}

	// A cluster node port blocks the same way as a row, except the app's own.
	starts = publicPortStarts(nil, mine.AppID, orchestrator.PublicPortUDP, 2, 31000, 31009, []int32{31005})
	for _, s := range starts {
		if s <= 31005 && 31005 < s+2 {
			t.Errorf("start %d covers the cluster's 31005", s)
		}
	}
}

// Sleep and public ports are mutually exclusive in both directions: nothing
// but an HTTP request can wake a sleeper, and media arrives on no HTTP
// request.
func TestPublicPortsKeepAnAppAwake(t *testing.T) {
	ctx := context.Background()
	s, orch, pool := sleepService(t, Options{
		Waker: testWaker, AppDomain: "apps.pp-sleep.test",
		TCPProxyHost: "proxy.apps.test", PublicPortFirst: 32000, PublicPortLast: 32099,
	})
	id := owner(t, s, pool, "pp-sleep")
	a := sleepyApp(t, s, id, "sleepy-media")
	sleepOn(t, s, id, a.Name, 5*time.Minute)

	if _, err := s.AddPublicPorts(ctx, id, a.Name, "udp", 2); err != nil {
		t.Fatalf("AddPublicPorts: %v", err)
	}

	// By hand: refused with the reason.
	if err := s.SleepNow(ctx, id, a.Name); !errors.Is(err, ErrPublicPortsPreventSleep) {
		t.Errorf("SleepNow = %v, want ErrPublicPortsPreventSleep", err)
	}

	// By the idle sleeper: never a candidate, however long it is quiet.
	orch.setCount(a.Ref(), 3)
	if err := s.SleepIdleApps(ctx); err != nil {
		t.Fatalf("SleepIdleApps: %v", err)
	}
	backdate(t, pool, a.ID, 24*time.Hour)
	if err := s.SleepIdleApps(ctx); err != nil {
		t.Fatalf("SleepIdleApps: %v", err)
	}
	if got := mustGet(t, s, id, a.Name); got.Sleep.State != SleepAwake {
		t.Errorf("an app holding public ports went to sleep: %+v", got.Sleep)
	}

	// Once the ports are gone it is an ordinary app again.
	n, _ := s.Networking(ctx, id, a.Name)
	r := n.PublicPorts.Ranges[0]
	if err := s.RemovePublicPorts(ctx, id, a.Name, "udp", r.First, r.Last); err != nil {
		t.Fatalf("RemovePublicPorts: %v", err)
	}
	if err := s.SleepIdleApps(ctx); err != nil {
		t.Fatalf("SleepIdleApps: %v", err)
	}
	if got := mustGet(t, s, id, a.Name); got.Sleep.State != SleepAsleep {
		t.Errorf("after removing the ports it still does not sleep: %+v", got.Sleep)
	}

	// And the other direction: a sleeping app is refused with wake-first.
	if _, err := s.AddPublicPorts(ctx, id, a.Name, "udp", 2); err == nil ||
		!strings.Contains(err.Error(), "wake") {
		t.Errorf("adding to a sleeping app = %v, want told to wake it first", err)
	}
}
