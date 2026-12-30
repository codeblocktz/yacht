package domain

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

// fakeRouter records what the checker asked to be applied, and can refuse.
type fakeRouter struct {
	mu      sync.Mutex
	applied []uuid.UUID
	owners  []string
	fail    bool
}

func (f *fakeRouter) ApplyRouting(_ context.Context, ownerID string, appID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return context.DeadlineExceeded
	}
	f.applied = append(f.applied, appID)
	f.owners = append(f.owners, ownerID)
	return nil
}

func (f *fakeRouter) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.applied)
}

// checkerFor builds a checker whose clock the test controls.
func checkerFor(t *testing.T, res Resolver, router Router, at time.Time) *Checker {
	t.Helper()
	c := NewChecker(testPool(t), res, router, nil)
	c.now = func() time.Time { return at }
	return c
}

// dbNow is the database's clock, for a test's "now".
//
// A claim is due at the database's now() when it is made, and the checker
// compares that with the time it is handed. Handed this process's clock, a
// claim made a moment ago is still in the future wherever the database's clock
// runs ahead of it — Postgres in Docker Desktop's VM runs tens of milliseconds
// ahead of macOS — and nothing is due. CI's database shares the runner's
// clock, so there the two agree and the tests passed.
func dbNow(t *testing.T, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var now time.Time
	if err := pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatalf("database clock: %v", err)
	}
	return now
}

// The behaviour the whole phase exists for: a claim proves itself, with nobody
// pressing anything.
func TestAClaimProvesItselfWithoutBeingAsked(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-auto", "web", "ns-test-check-auto")
	q := dbgen.New(pool)

	c, err := AddCustom(ctx, q, a.OwnerID, a.ID,
		"shop.auto.test", "edge.domain.test", Reservations{AppDomain: "apps.domain.test"})
	if err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	router := &fakeRouter{}
	res := fakeResolver{cname: map[string]string{"shop.auto.test": "edge.domain.test."}}
	checker := checkerFor(t, res, router, dbNow(t, pool))

	if err := checker.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	row, err := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if err != nil {
		t.Fatalf("GetCustomDomain: %v", err)
	}
	if State(row.State) != StateVerified {
		t.Fatalf("state = %q, want verified until workload convergence", row.State)
	}
	if router.calls() != 1 {
		t.Fatalf("routing applied %d times, want once", router.calls())
	}
	if router.owners[0] != a.OwnerID {
		t.Errorf("applied for owner %q, want %q", router.owners[0], a.OwnerID)
	}
	if !hasHost(mustHosts(t, ctx, q, a.ID), "shop.auto.test") {
		t.Error("a proven domain is not routed")
	}
}

// A claim with no record yet settles into awaiting_dns and says so, rather than
// sitting in pending forever waiting for a click.
func TestAClaimWithNoRecordSettlesIntoWaiting(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-wait", "web", "ns-test-check-wait")
	q := dbgen.New(pool)

	c, err := AddCustom(ctx, q, a.OwnerID, a.ID,
		"shop.wait.test", "edge.domain.test", Reservations{AppDomain: "apps.domain.test"})
	if err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	router := &fakeRouter{}
	res := fakeResolver{addrs: map[string][]string{"edge.domain.test": {"198.51.100.1"}}}
	if err := checkerFor(t, res, router, dbNow(t, pool)).Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	row, _ := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State) != StateAwaitingDNS {
		t.Fatalf("state = %q, want awaiting_dns", row.State)
	}
	if row.LastCheckedAt.Time.IsZero() {
		t.Error("nothing recorded when the check ran")
	}
	if router.calls() != 0 {
		t.Errorf("routing was applied for a domain that does not resolve")
	}
}

// A domain pointing elsewhere records where, which is the sentence that ends
// the support conversation.
func TestAMisdirectedDomainRecordsWhereItPoints(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-mis", "web", "ns-test-check-mis")
	q := dbgen.New(pool)

	c, err := AddCustom(ctx, q, a.OwnerID, a.ID,
		"shop.mis.test", "edge.domain.test", Reservations{AppDomain: "apps.domain.test"})
	if err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	res := fakeResolver{
		cname: map[string]string{"shop.mis.test": "ghs.googlehosted.com."},
		addrs: map[string][]string{
			"shop.mis.test":    {"203.0.113.9"},
			"edge.domain.test": {"198.51.100.1"},
		},
	}
	if err := checkerFor(t, res, &fakeRouter{}, dbNow(t, pool)).Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	row, _ := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State) != StateMisdirected {
		t.Fatalf("state = %q, want misdirected", row.State)
	}
	if row.Observed != "points at ghs.googlehosted.com" {
		t.Errorf("observed = %q, want the record that is actually there", row.Observed)
	}
}

// The gap this closes: a domain used to be marked proven and then applied, so an
// apply that failed left a verified row absent from the Ingress with nothing
// that would ever retry it.
func TestADomainIsNotCalledRoutedUntilTheApplyTakes(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-noapply", "web", "ns-test-check-noapply")
	q := dbgen.New(pool)

	c, err := AddCustom(ctx, q, a.OwnerID, a.ID,
		"shop.noapply.test", "edge.domain.test", Reservations{AppDomain: "apps.domain.test"})
	if err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	res := fakeResolver{cname: map[string]string{"shop.noapply.test": "edge.domain.test."}}
	broken := &fakeRouter{fail: true}
	if err := checkerFor(t, res, broken, dbNow(t, pool)).Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	row, _ := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State) != StateVerified {
		t.Fatalf("state = %q, want verified — routed would claim an Ingress that was never written", row.State)
	}

	// The next pass can request convergence again, but only observed workload
	// metadata may promote the domain to routed.
	working := &fakeRouter{}
	later := checkerFor(t, res, working, dbNow(t, pool).Add(time.Hour))
	if err := later.Pass(ctx); err != nil {
		t.Fatalf("second Pass: %v", err)
	}
	row, _ = q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State) != StateVerified {
		t.Fatalf("state after retry = %q, want verified", row.State)
	}
	if _, err := q.MarkVerifiedDomainsRoutedForApp(ctx,
		dbgen.MarkVerifiedDomainsRoutedForAppParams{OwnerID: a.OwnerID, AppID: a.ID}); err != nil {
		t.Fatalf("mark observed routing: %v", err)
	}
	row, _ = q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State) != StateRouted {
		t.Fatalf("state after observed convergence = %q, want routed", row.State)
	}
}

// A live domain whose record is deleted must leave the Ingress. Nothing did
// this before, because nothing ever re-checked.
func TestTheCheckerWithdrawsADomainThatDrifts(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-drift", "web", "ns-test-check-drift")
	q := dbgen.New(pool)

	c, err := AddCustom(ctx, q, a.OwnerID, a.ID,
		"shop.checkdrift.test", "edge.domain.test", Reservations{AppDomain: "apps.domain.test"})
	if err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	working := fakeResolver{cname: map[string]string{"shop.checkdrift.test": "edge.domain.test."}}
	router := &fakeRouter{}
	if err := checkerFor(t, working, router, dbNow(t, pool)).Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if _, err := q.MarkVerifiedDomainsRoutedForApp(ctx,
		dbgen.MarkVerifiedDomainsRoutedForAppParams{OwnerID: a.OwnerID, AppID: a.ID}); err != nil {
		t.Fatalf("mark observed routing: %v", err)
	}
	if !hasHost(mustHosts(t, ctx, q, a.ID), "shop.checkdrift.test") {
		t.Fatal("the domain never became routed")
	}

	// The customer deletes the record. The platform's own target still
	// resolves, which is what makes this their change rather than our outage.
	deleted := fakeResolver{addrs: map[string][]string{"edge.domain.test": {"198.51.100.1"}}}
	// Well past the settled re-check interval, so the row is due again.
	future := dbNow(t, pool).Add(settledRecheck + time.Hour)
	if err := checkerFor(t, deleted, router, future).Pass(ctx); err != nil {
		t.Fatalf("drift Pass: %v", err)
	}

	row, _ := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State) != StateDrifted {
		t.Fatalf("state = %q, want drifted", row.State)
	}
	if hasHost(mustHosts(t, ctx, q, a.ID), "shop.checkdrift.test") {
		t.Error("a drifted domain is still routed")
	}
	if router.calls() != 2 {
		t.Errorf("routing applied %d times, want twice — once to add, once to withdraw", router.calls())
	}
}

// A live domain is not looked at on every pass. Without the backoff every
// domain on the install would be a DNS lookup every five seconds forever.
func TestASettledDomainIsNotRecheckedImmediately(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-settled", "web", "ns-test-check-settled")
	q := dbgen.New(pool)

	if _, err := AddCustom(ctx, q, a.OwnerID, a.ID,
		"shop.settled.test", "edge.domain.test", Reservations{AppDomain: "apps.domain.test"}); err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	res := fakeResolver{cname: map[string]string{"shop.settled.test": "edge.domain.test."}}
	router := &fakeRouter{}
	at := dbNow(t, pool)

	if err := checkerFor(t, res, router, at).Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	// A second pass moments later must find nothing due.
	if err := checkerFor(t, res, router, at.Add(CheckInterval)).Pass(ctx); err != nil {
		t.Fatalf("second Pass: %v", err)
	}

	if router.calls() != 1 {
		t.Errorf("routing applied %d times, want once — the second pass should have found nothing due", router.calls())
	}
}

// Claiming leases the row, so a second checker running concurrently does not
// redo the same work. This is what makes the loop safe on several replicas.
func TestClaimingLeasesARowAwayFromOtherCheckers(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-lease", "web", "ns-test-check-lease")
	q := dbgen.New(pool)

	if _, err := AddCustom(ctx, q, a.OwnerID, a.ID,
		"shop.lease.test", "edge.domain.test", Reservations{AppDomain: "apps.domain.test"}); err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	at := dbNow(t, pool)
	first, err := q.ClaimDomainsDueForCheck(ctx, dbgen.ClaimDomainsDueForCheckParams{
		DueBefore: at, LeaseUntil: at.Add(checkLease), Lim: checkBatch,
	})
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first claim took %d rows, want 1", len(first))
	}

	second, err := q.ClaimDomainsDueForCheck(ctx, dbgen.ClaimDomainsDueForCheckParams{
		DueBefore: at, LeaseUntil: at.Add(checkLease), Lim: checkBatch,
	})
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("second claim took %d rows, want none — the lease did not hold", len(second))
	}
}

// A managed hostname is issued by the platform and needs no proof. Checking one
// would be this install asking DNS about its own wildcard, forever.
func TestTheCheckerIgnoresPlatformHostnames(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-managed", "web", "ns-test-check-managed")
	q := dbgen.New(pool)

	if _, err := EnsureManaged(ctx, q, ManagedInput{
		OwnerID: a.OwnerID, AppID: a.ID, AppName: a.Name,
		AppDomain: "apps.domain.test", TLS: true,
	}); err != nil {
		t.Fatalf("EnsureManaged: %v", err)
	}

	at := dbNow(t, pool)
	claimed, err := q.ClaimDomainsDueForCheck(ctx, dbgen.ClaimDomainsDueForCheckParams{
		DueBefore: at, LeaseUntil: at.Add(checkLease), Lim: checkBatch,
	})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	for _, row := range claimed {
		if row.Managed {
			t.Fatalf("the checker claimed a platform hostname: %s", row.Host)
		}
	}
}

// Nothing runs at all without a resolver. An install that cannot look anything
// up would otherwise record the same failure every five seconds forever.
func TestTheCheckerDoesNothingWithoutAResolver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Run returns immediately rather than blocking on the ticker.
	NewChecker(testPool(t), nil, &fakeRouter{}, nil).Run(ctx)
}

func mustHosts(t *testing.T, ctx context.Context, q *dbgen.Queries, appID uuid.UUID) []string {
	t.Helper()
	hosts, err := RoutableHosts(ctx, q, appID)
	if err != nil {
		t.Fatalf("RoutableHosts: %v", err)
	}
	return hosts
}

// configVersion is the app's, which the app reconciler converges the cluster
// to: a version it has not seen is an apply it still owes.
func configVersion(t *testing.T, pool *pgxpool.Pool, appID uuid.UUID) int64 {
	t.Helper()
	var v int64
	if err := pool.QueryRow(context.Background(),
		`SELECT config_version FROM apps WHERE id = $1`, appID).Scan(&v); err != nil {
		t.Fatalf("read config version: %v", err)
	}
	return v
}

// routedClaim is a custom domain claimed and routed before host was reserved.
func routedClaim(t *testing.T, pool *pgxpool.Pool, a dbgen.App, host string) Custom {
	t.Helper()
	ctx := context.Background()
	q := dbgen.New(pool)
	c, err := AddCustom(ctx, q, a.OwnerID, a.ID, host, "edge.domain.test", Reservations{})
	if err != nil {
		t.Fatalf("AddCustom: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE domains SET state = 'routed', next_check_at = now() WHERE id = $1`, c.ID); err != nil {
		t.Fatalf("route the claim: %v", err)
	}
	return c
}

// A routed claim on a name that has become reserved is withdrawn by the
// checker, and the withdrawal is carried by the app's config version, which
// moves with the state: a router that fails to hear about it costs the
// notice, not the withdrawal, and nothing has to remember to ask again.
func TestTheCheckerWithdrawsAReservedNameEvenWhenTheRouterFails(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-reserved", "web", "ns-test-check-reserved")
	q := dbgen.New(pool)
	c := routedClaim(t, pool, a, "registry.checkreserved.test")
	before := configVersion(t, pool, a.ID)

	here := fakeResolver{cname: map[string]string{"registry.checkreserved.test": "edge.domain.test."}}
	router := &fakeRouter{fail: true}
	checker := checkerFor(t, here, router, dbNow(t, pool).Add(time.Second)).
		Reserving(func(context.Context) (Reservations, error) {
			return Reservations{Names: []string{"registry.checkreserved.test"}}, nil
		})
	if err := checker.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	row, _ := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State).Routable() {
		t.Fatalf("a reserved name is %q after a pass, want it withdrawn", row.State)
	}
	if hasHost(mustHosts(t, ctx, q, a.ID), "registry.checkreserved.test") {
		t.Error("a reserved name is still among the app's routable hosts")
	}
	if after := configVersion(t, pool, a.ID); after != before+1 {
		t.Errorf("config version %d → %d with the router failing; want it moved, so the "+
			"reconciler takes the name off the Ingress regardless", before, after)
	}
}

// A pass that cannot say what is reserved checks nothing: proving a name it
// should have refused is worse than a pass that waits for the next.
func TestAPassThatCannotReadTheReservationsChecksNothing(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-noreserve", "web", "ns-test-check-noreserve")
	q := dbgen.New(pool)
	c, err := AddCustom(ctx, q, a.OwnerID, a.ID, "shop.noreserve.test", "edge.domain.test", Reservations{})
	if err != nil {
		t.Fatalf("AddCustom: %v", err)
	}

	here := fakeResolver{cname: map[string]string{"shop.noreserve.test": "edge.domain.test."}}
	checker := checkerFor(t, here, &fakeRouter{}, dbNow(t, pool).Add(time.Second)).
		Reserving(func(context.Context) (Reservations, error) {
			return Reservations{}, context.DeadlineExceeded
		})
	if err := checker.Pass(ctx); err == nil {
		t.Fatal("Pass succeeded without knowing what is reserved")
	}
	row, _ := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: c.ID})
	if State(row.State) != StatePending || row.LastCheckedAt.Valid {
		t.Errorf("the claim was checked anyway: state %q, last checked %v", row.State, row.LastCheckedAt)
	}
}

// firstPanics panics on the first host it is asked for, every time.
type firstPanics struct {
	fakeResolver
	bad *string
}

func (f firstPanics) LookupCNAME(ctx context.Context, host string) (string, error) {
	if *f.bad == "" {
		*f.bad = host
	}
	if *f.bad == host {
		panic("a nil the answer did not expect")
	}
	return f.fakeResolver.LookupCNAME(ctx, host)
}

// One domain whose check panics leaves the ones after it checked.
func TestADomainThatPanicsLeavesTheRestChecked(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	a := seedApp(t, pool, "test-check-panic", "web", "ns-test-check-panic")
	q := dbgen.New(pool)
	res := fakeResolver{cname: map[string]string{}}
	ids := map[string]uuid.UUID{}
	for _, host := range []string{"one.panic.test", "two.panic.test", "three.panic.test"} {
		c, err := AddCustom(ctx, q, a.OwnerID, a.ID, host, "edge.domain.test", Reservations{AppDomain: "apps.domain.test"})
		if err != nil {
			t.Fatalf("AddCustom: %v", err)
		}
		res.cname[host], ids[host] = "edge.domain.test.", c.ID
	}
	var bad string
	if err := checkerFor(t, firstPanics{res, &bad}, &fakeRouter{}, dbNow(t, pool)).Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if bad == "" {
		t.Fatal("nothing was looked up")
	}
	for host, id := range ids {
		row, err := q.GetCustomDomain(ctx, dbgen.GetCustomDomainParams{OwnerID: a.OwnerID, ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if (State(row.State) == StateVerified) == (host == bad) {
			t.Errorf("%s is %s, after %s panicked", host, row.State, bad)
		}
	}
}
