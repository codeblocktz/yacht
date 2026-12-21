package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/codeblocktz/yacht/internal/orchestrator"
	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

// Public ports are for the protocols a TCP proxy cannot serve: the app tells
// its peer which port it is listening on, so the number outside the cluster
// has to be that number. One allocation is always contiguous because media
// stacks are configured with a range, not a bag of numbers.

// maxPublicPortsPerCall keeps one request, and the Service and NetworkPolicy
// it becomes, small enough to read and to roll back by hand.
const maxPublicPortsPerCall = 100

// ErrNoPublicPorts means no contiguous block of the size asked for is free in
// the install's range. Individual ports may still be free; they are not an
// answer for an application configured with a range.
var ErrNoPublicPorts = errors.New(
	"app: no contiguous block of public ports that size is free on this install")

// PublicPortRange is one contiguous run of same-protocol ports an app holds.
type PublicPortRange struct {
	Protocol    orchestrator.PublicPortProtocol
	First, Last int32
}

// Count is how many ports the range is.
func (r PublicPortRange) Count() int32 { return r.Last - r.First + 1 }

// String is first-last/PROTO.
func (r PublicPortRange) String() string {
	return strconv.Itoa(int(r.First)) + "-" + strconv.Itoa(int(r.Last)) +
		"/" + strings.ToUpper(string(r.Protocol))
}

// Address is host:first-last/PROTO, as peers are configured with it.
func (r PublicPortRange) Address(host string) string {
	return host + ":" + r.String()
}

// PublicPorts is what an app holds directly on the cluster's machines.
type PublicPorts struct {
	// Available is whether this install offers public ports at all. Existing
	// ranges are still listed when it does not: they are routing the app may
	// still depend on, not state a configuration change erases.
	Available bool

	Host   string
	Ranges []PublicPortRange

	// Unavailable says why more cannot be added, empty when they can.
	Unavailable string
}

// publicPortsOffered is whether the install is configured to allocate them.
func (s *Service) publicPortsOffered() bool {
	return s.opts.TCPProxyHost != "" && s.opts.PublicPortFirst != 0 &&
		s.opts.PublicPortLast >= s.opts.PublicPortFirst
}

// attachPublicPorts fills in Networking.PublicPorts.
func (s *Service) attachPublicPorts(ctx context.Context, a App, out *Networking) error {
	rows, err := s.q.ListPublicPortsByApp(ctx, dbgen.ListPublicPortsByAppParams{
		OwnerID: a.OwnerID, AppID: a.ID,
	})
	if err != nil {
		return fmt.Errorf("app: read public ports: %w", err)
	}
	out.PublicPorts = PublicPorts{
		Available: s.publicPortsOffered(),
		Host:      s.opts.TCPProxyHost,
		Ranges:    publicPortRanges(rows),
	}
	if out.PublicPorts.Available {
		out.PublicPorts.Unavailable, err = s.publicPortsUnavailable(ctx, a)
		if err != nil {
			return err
		}
	}
	return nil
}

// publicPortRanges folds rows ordered by protocol and port into contiguous
// runs. Ordering makes a run one range however many times it was added in.
func publicPortRanges(rows []dbgen.PublicPort) []PublicPortRange {
	var out []PublicPortRange
	for _, row := range rows {
		protocol := orchestrator.PublicPortProtocol(row.Protocol)
		if len(out) > 0 {
			last := &out[len(out)-1]
			if last.Protocol == protocol && row.Port == last.Last+1 {
				last.Last = row.Port
				continue
			}
		}
		out = append(out, PublicPortRange{Protocol: protocol, First: row.Port, Last: row.Port})
	}
	return out
}

// publicPortsUnavailable says why the form cannot offer another range, or ""
// when it can. Only a reading for display: AddPublicPorts checks everything
// again under the locks that make it true.
func (s *Service) publicPortsUnavailable(ctx context.Context, a App) (string, error) {
	switch {
	case !a.Source.Workload():
		return "This app has no workload to listen on the ports.", nil
	case a.CronSchedule != "":
		return "An app on a schedule runs only while a run lasts, so it cannot hold public ports.", nil
	case a.Sleep.State == SleepAsleep:
		return "This app is asleep. Wake it before adding public ports.", nil
	case a.Sleep.State == SleepWaking:
		return "This app is waking. Wait for it to wake before adding public ports.", nil
	}
	quota, err := s.Quota(ctx, a.OwnerID)
	if err != nil {
		return "", err
	}
	if quota.NoPublicPorts {
		return "This team's quota does not allow public ports. Ask whoever runs this install to change it.", nil
	}
	if quota.PublicPorts > 0 {
		held, err := s.q.CountPublicPorts(ctx, a.OwnerID)
		if err != nil {
			return "", fmt.Errorf("app: count public ports: %w", err)
		}
		if held >= int64(quota.PublicPorts) {
			return fmt.Sprintf("This team already holds all %d public ports its quota allows. "+
				"Remove some, or ask whoever runs this install to raise it.", quota.PublicPorts), nil
		}
	}
	return "", nil
}

func parsePublicPortProtocol(raw string) (orchestrator.PublicPortProtocol, error) {
	switch protocol := orchestrator.PublicPortProtocol(strings.ToLower(strings.TrimSpace(raw))); protocol {
	case orchestrator.PublicPortTCP, orchestrator.PublicPortUDP:
		return protocol, nil
	default:
		return "", errors.New("the protocol must be tcp or udp")
	}
}

// AddPublicPorts gives an app count contiguous ports of one protocol, all or
// none. One port number is never another app's in either protocol: the
// allocation transaction is install-wide, and the same number in the other
// protocol is free only to the app already holding it.
func (s *Service) AddPublicPorts(
	ctx context.Context, ownerID, name, protocol string, count int32,
) (PublicPortRange, error) {
	proto, err := parsePublicPortProtocol(protocol)
	if err != nil {
		return PublicPortRange{}, err
	}
	if count < 1 || count > maxPublicPortsPerCall {
		return PublicPortRange{}, fmt.Errorf("choose between 1 and %d public ports at a time", maxPublicPortsPerCall)
	}
	if !s.publicPortsOffered() {
		return PublicPortRange{}, errors.New("this install does not offer public ports yet — ask your operator to turn them on")
	}
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return PublicPortRange{}, err
	}
	if err := publicPortAppRefusal(a); err != nil {
		return PublicPortRange{}, err
	}

	var out PublicPortRange
	// Sleep takes this same lock and re-reads the rows under it, so an add
	// cannot pass its awake check here while a sleep commits underneath it.
	err = s.withAppConvergenceLock(ctx, a.ID, func() error {
		row, err := s.q.GetAppByID(ctx, dbgen.GetAppByIDParams{OwnerID: a.OwnerID, ID: a.ID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("app: re-read app for public ports: %w", err)
		}
		fresh := toApp(row)
		if err := publicPortAppRefusal(fresh); err != nil {
			return err
		}
		out, err = s.claimPublicPorts(ctx, fresh, proto, count)
		return err
	})
	if err != nil {
		return PublicPortRange{}, err
	}
	if err := s.routingChanged(ctx, a); err != nil {
		return PublicPortRange{}, err
	}
	s.log.Info("public ports added", slog.String("app", a.Name),
		slog.String("protocol", string(proto)), slog.Int("first", int(out.First)),
		slog.Int("last", int(out.Last)))
	return out, nil
}

// publicPortAppRefusal is what makes an app unable to hold public ports.
func publicPortAppRefusal(a App) error {
	switch {
	case !a.Source.Workload():
		return ErrNoWorkload
	case a.CronSchedule != "":
		return errors.New("an app on a schedule cannot hold public ports — it is not running between runs")
	case a.Sleep.State == SleepAsleep:
		return errors.New("this app is asleep; wake it before adding public ports")
	case a.Sleep.State == SleepWaking:
		return errors.New("this app is waking; wait for it to wake before adding public ports")
	}
	return nil
}

// claimPublicPorts picks a contiguous block at random among those that fit
// and records every port in one transaction. At random for the same reason as
// a TCP proxy's port: a range just given up must not be the next one handed to
// whoever asks while its peers still remember it. The advisory transaction
// lock makes the gap read and the inserts one decision across replicas; a
// write outside it meets the unique index and the loser tries again.
func (s *Service) claimPublicPorts(
	ctx context.Context, a App, protocol orchestrator.PublicPortProtocol, count int32,
) (PublicPortRange, error) {
	first, last := s.opts.PublicPortFirst, s.opts.PublicPortLast
	if first == 0 || last < first {
		return PublicPortRange{}, errors.New("app: no public ports are configured")
	}
	cluster, err := s.clusterNodePorts(ctx)
	if err != nil {
		return PublicPortRange{}, err
	}
	for range 5 {
		out, err := s.claimPublicPortsOnce(ctx, a, protocol, count, first, last, cluster)
		if err == nil {
			return out, nil
		}
		if !isUniqueViolation(err) {
			return PublicPortRange{}, err
		}
	}
	return PublicPortRange{}, ErrNoPublicPorts
}

func (s *Service) claimPublicPortsOnce(
	ctx context.Context, a App, protocol orchestrator.PublicPortProtocol,
	count, first, last int32, cluster []int32,
) (PublicPortRange, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PublicPortRange{}, fmt.Errorf("app: begin public ports: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op once committed
	q := s.q.WithTx(tx)

	// The team's quota row first and then the install-wide allocation lock,
	// in that order everywhere, so no two waiters can each hold what the
	// other needs. The quota check counts rows in this same transaction.
	if err := s.withinQuota(ctx, q, a.OwnerID, quotaChange{PublicPorts: int64(count)}); err != nil {
		return PublicPortRange{}, err
	}
	if err := q.LockPublicPortAllocation(ctx); err != nil {
		return PublicPortRange{}, fmt.Errorf("app: lock public port allocation: %w", err)
	}
	rows, err := q.ListPublicPortHolds(ctx, dbgen.ListPublicPortHoldsParams{First: first, Last: last})
	if err != nil {
		return PublicPortRange{}, fmt.Errorf("app: list public ports: %w", err)
	}
	starts := publicPortStarts(rows, a.ID, protocol, count, first, last, cluster)
	if len(starts) == 0 {
		return PublicPortRange{}, ErrNoPublicPorts
	}
	start := starts[rand.IntN(len(starts))]
	for port := start; port < start+count; port++ {
		if err := q.CreatePublicPort(ctx, dbgen.CreatePublicPortParams{
			OwnerID: a.OwnerID, AppID: a.ID, Protocol: string(protocol), Port: port,
		}); err != nil {
			return PublicPortRange{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return PublicPortRange{}, fmt.Errorf("app: commit public ports: %w", err)
	}
	return PublicPortRange{Protocol: protocol, First: start, Last: start + count - 1}, nil
}

// clusterNodePorts is every node port already held in the cluster, where the
// orchestrator can say. An implementation without the concept cannot answer,
// and allocation goes by the table alone; one that can answer and fails must
// fail the add, because guessing would hand out a port the cluster then
// refuses after the row exists.
func (s *Service) clusterNodePorts(ctx context.Context) ([]int32, error) {
	lister, ok := s.orch.(orchestrator.NodePortLister)
	if !ok {
		return nil, nil
	}
	ports, err := lister.NodePorts(ctx)
	if err != nil {
		return nil, fmt.Errorf("app: list cluster node ports: %w", err)
	}
	return ports, nil
}

// publicPortStarts is every start a contiguous block of count may have. A
// number another app holds in either protocol is blocked, as is one any
// Service in the cluster already holds; the app's own rows are excepted from
// the cluster list because they are the Service this feature itself applied.
// The same app may hold one number in TCP and UDP, which are different
// sockets; nobody else may hold either.
func publicPortStarts(
	rows []dbgen.PublicPort, appID uuid.UUID, protocol orchestrator.PublicPortProtocol,
	count, first, last int32, cluster []int32,
) []int32 {
	own := make(map[int32]bool)
	for _, row := range rows {
		if row.AppID == appID {
			own[row.Port] = true
		}
	}
	blocked := make(map[int32]bool)
	for _, port := range cluster {
		if !own[port] {
			blocked[port] = true
		}
	}
	for _, row := range rows {
		if row.AppID != appID || row.Protocol == string(protocol) {
			blocked[row.Port] = true
		}
	}
	var starts []int32
	for start := first; start+count-1 <= last; start++ {
		free := true
		for port := start; port < start+count; port++ {
			if blocked[port] {
				free = false
				break
			}
		}
		if free {
			starts = append(starts, start)
		}
	}
	return starts
}

// RemovePublicPorts removes a range only where every row belongs to this app:
// the query is scoped to it, so a form edited to name somebody else's ports
// removes nothing of theirs.
func (s *Service) RemovePublicPorts(
	ctx context.Context, ownerID, name, protocol string, first, last int32,
) error {
	proto, err := parsePublicPortProtocol(protocol)
	if err != nil {
		return err
	}
	if first < 1 || last > 65535 || first > last {
		return errors.New("the port range must be within 1-65535, lowest first")
	}
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return err
	}
	rows, err := s.q.DeletePublicPorts(ctx, dbgen.DeletePublicPortsParams{
		OwnerID: ownerID, AppID: a.ID, Protocol: string(proto), First: first, Last: last,
	})
	if err != nil {
		return fmt.Errorf("app: remove public ports: %w", err)
	}
	if rows == 0 {
		return nil
	}
	if err := s.routingChanged(ctx, a); err != nil {
		return err
	}
	s.log.Info("public ports removed", slog.String("app", a.Name),
		slog.String("protocol", string(proto)), slog.Int("first", int(first)),
		slog.Int("last", int(last)))
	return nil
}

// publicPortsFor is what an apply hands the cluster: the app's rows, while
// the install offers public ports. Like the TCP proxy, a read failure fails
// the apply rather than being mistaken for none, because none removes the
// Service until the rows are read again.
func (s *Service) publicPortsFor(
	ctx context.Context, q *dbgen.Queries, a App,
) ([]orchestrator.PublicPort, error) {
	if !s.publicPortsOffered() {
		return nil, nil
	}
	rows, err := q.ListPublicPortsByApp(ctx, dbgen.ListPublicPortsByAppParams{
		OwnerID: a.OwnerID, AppID: a.ID,
	})
	if err != nil {
		return nil, fmt.Errorf("app: read public ports: %w", err)
	}
	out := make([]orchestrator.PublicPort, 0, len(rows))
	for _, row := range rows {
		out = append(out, orchestrator.PublicPort{
			Protocol: orchestrator.PublicPortProtocol(row.Protocol), Port: row.Port,
		})
	}
	return out, nil
}
