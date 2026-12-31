// Package app is the engine's workload lifecycle: the layer that keeps the
// database and the cluster agreeing with each other.
//
// The database is the source of truth for which apps exist; the cluster is the
// source of truth for how they are doing. Neither is asked the other's
// question, which is why listing apps never enumerates Deployments and status
// is never cached in a column that can go stale.
package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/codeblocktz/yacht/internal/backup"
	"github.com/codeblocktz/yacht/internal/bucket"
	"github.com/codeblocktz/yacht/internal/domain"
	"github.com/codeblocktz/yacht/internal/egress"
	"github.com/codeblocktz/yacht/internal/github"
	"github.com/codeblocktz/yacht/internal/guard"
	"github.com/codeblocktz/yacht/internal/orchestrator"
	"github.com/codeblocktz/yacht/internal/secret"
	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

// ErrNotFound is returned when an app does not exist for the given owner.
var ErrNotFound = errors.New("app: not found")

// ErrNameTaken is returned when an owner already has an app with that name.
var ErrNameTaken = errors.New("app: name already in use")

// ErrNoBaselineRelease means a legacy app has no immutable runtime truth yet.
// Falling back to mutable desired fields would make the active pointer a lie.
var ErrNoBaselineRelease = errors.New("app: no baseline release yet")

// App is a workload as the engine sees it: the stored record plus whatever the
// cluster currently reports.
type App struct {
	ID        uuid.UUID
	OwnerID   string
	Name      string
	Namespace string
	Image     string
	Replicas  int32
	Port      int32

	// Source is what this app was created from, and Internal keeps it off the
	// public internet.
	Source   Source
	Internal bool

	// Repo is where the source comes from, for an app built rather than
	// pulled. Zero on an image-sourced app.
	Repo Repo

	// GitHubPaused is why builds from a repository chosen through the GitHub
	// App have stopped — one of the GitHubPaused* reasons — and empty while
	// they have not. The app keeps running on its last image either way.
	GitHubPaused string

	// RunAsUser is the numeric uid a built image runs as, discovered by the
	// build. Zero means unknown, which is every app not built from source.
	RunAsUser int64

	// ConfigVersion changes whenever editable runtime state or a live overlay
	// changes. ActiveReleaseID is the sole database answer to what is serving;
	// deployment status records only how an attempt ended.
	ConfigVersion   int64
	ActiveReleaseID *uuid.UUID
	BaselineState   string
	BaselineError   string

	// HealthPath is an HTTP path reporting whether the app is serving. Empty
	// means no probe. Liveness lets the same path also restart the container.
	HealthPath string
	Liveness   bool

	// StartCommand replaces the image's own command when set, and
	// PreDeployCommand runs once before each new version takes traffic. Both
	// are shell command lines, and both are empty unless somebody set them.
	StartCommand     string
	PreDeployCommand string

	// CronSchedule runs the app on a schedule instead of all the time; empty
	// keeps it running. RestartPolicy and RestartMaxRetries say what a crash
	// costs it, and HealthTimeoutSeconds how long a new version has to
	// become ready, zero being the engine's own. See orchestrator.AppSpec.
	CronSchedule         string
	RestartPolicy        orchestrator.RestartPolicy
	RestartMaxRetries    int32
	HealthTimeoutSeconds int32

	// DockerfilePath is the Dockerfile a build uses, relative to the
	// repository's subdirectory; empty is the one named Dockerfile there.
	// WatchPaths are gitignore-style patterns, from the repository's root: a
	// push that changes no file they match does not deploy. Both are read by
	// the next build, like the repository itself.
	DockerfilePath string
	WatchPaths     []string

	// Variables are this app's environment. A secret's value is not carried
	// here — see Variable.
	Variables []Variable

	CPURequest    string
	CPULimit      string
	MemoryRequest string
	MemoryLimit   string

	CreatedAt time.Time
	UpdatedAt time.Time

	// ProjectID is the canvas this app belongs to.
	ProjectID uuid.UUID

	// EnvSlug is the environment the app is in — production, or one made
	// beside it — and Service what the canvas calls it there. The name is
	// what addresses the app; web in staging is the app web-staging, and its
	// Service is web.
	EnvSlug string
	Service string

	// X and Y are where somebody dragged the card to, nil when nobody has.
	// Nil rather than zero because (0,0) is a position a person can choose,
	// and an app pinned to the corner must not be re-laid-out on every render.
	X, Y *int32

	// Status is read live from the cluster. Zero value means the cluster did
	// not answer — which is different from "not running" and is rendered
	// differently.
	Status      orchestrator.AppStatus
	StatusKnown bool

	// LastDeploy is how the most recent deployment ended.
	//
	// A different question from Status, and the one a list of apps could not
	// answer: a failed deploy leaves the previous workload running, so the app
	// stays green while the change somebody made never took. Empty on an app
	// that has never been deployed.
	LastDeploy string
	// LastDeployID is that deployment, uuid.Nil with none; read only where
	// something links to it.
	LastDeployID uuid.UUID

	// Host is the platform-issued hostname, empty when no app domain is
	// configured. Read from the domains table rather than stored on the app,
	// so there is one place a hostname lives.
	Host string
	// CustomHost is the first custom domain claimed for the app that is
	// routed, empty with none. Somebody who brought their own name wants to
	// be shown it; one still pending or failed answers nothing, and is never
	// here.
	CustomHost string

	// Volumes is the storage attached to this app, read alongside it.
	Volumes []Volume

	// HTTPSOnly and CNAMEOnly are the app's routing choices, written as
	// annotations on its Ingress.
	HTTPSOnly bool
	CNAMEOnly bool

	// TLS reports whether the platform serves Host over TLS. Populated on
	// read from configuration rather than stored, because it is a property of
	// the install and not of the app.
	TLS bool

	// Sleep is whether the app sleeps when idle, and whether it is asleep.
	// A sleeping app's Status reads stopped — it has no pods — and this is
	// what says why.
	Sleep Sleep

	// Region is the region recorded for the app, empty where none is: every
	// app on an install with no regions, and one made before regions existed
	// that has not been recorded yet. AppRegion says where such an app is
	// taken to be.
	Region string
}

// Deployment is one recorded attempt to run a version of an app.
type Deployment struct {
	ID         uuid.UUID
	AppID      uuid.UUID
	ReleaseID  *uuid.UUID
	Image      string
	Revision   string
	Trigger    string
	ActorKind  string
	ActorID    string
	IsActive   bool
	Status     string
	Message    string
	StartedAt  time.Time
	FinishedAt *time.Time
}

// Source describes where a deployment was triggered from.
//
// Only "image" exists today. It is a method rather than a stored column
// because the answer is derived from the revision, and a column would need a
// migration the first time a build pipeline is added.
func (d Deployment) Source() string {
	switch {
	case strings.HasPrefix(d.Revision, "git:"):
		return "Git"
	case d.Revision == RollbackTrigger:
		return "rollback"
	case strings.HasPrefix(d.Revision, PushTriggerPrefix):
		return "push"
	case strings.HasPrefix(d.Revision, UploadTriggerPrefix):
		return "CLI"
	case d.Revision == "initial", d.Revision == "":
		return "image"
	}
	return "image"
}

// Ref converts an App to an orchestrator reference.
func (a App) Ref() orchestrator.Ref {
	return orchestrator.Ref{
		Owner:     orchestrator.OwnerID(a.OwnerID),
		Namespace: a.Namespace,
		Name:      a.Name,
	}
}

// URLScheme is the scheme an app can actually be reached on.
//
// It follows HTTPSOnly rather than TLS, and the difference is the whole point.
// TLS says whether the platform has a certificate anybody will trust;
// HTTPSOnly decides which of the ingress controller's entrypoints serves this
// app at all. An app that is HTTPS-only on an install with no certificate is
// still only reachable over https — it simply presents the controller's
// default certificate when it gets there.
//
// Reading TLS here is what produced a dashboard offering http:// links to
// apps that answer nothing on port 80, which is the exact failure this method
// exists to prevent.
func (a App) URLScheme() string {
	if a.HTTPSOnly || a.TLS {
		return "https"
	}
	return "http"
}

// DisplayHost is where the app answers, as a card or heading shows it: its
// live custom domain where it has one, the platform hostname otherwise.
func (a App) DisplayHost() string {
	if a.CustomHost != "" {
		return a.CustomHost
	}
	return a.Host
}

// DisplayURL is DisplayHost as a link. A custom domain is always https: it is
// routed only once proven, and every one is claimed with TLS on.
func (a App) DisplayURL() string {
	if a.CustomHost != "" {
		return "https://" + a.CustomHost
	}
	return a.URLScheme() + "://" + a.Host
}

// UntrustedCert reports that this app is served over https with a certificate
// nobody will trust.
//
// Worth saying rather than leaving to a browser warning: the warning names the
// certificate, not the reason, and the reason is that this install has no
// wildcard certificate configured.
func (a App) UntrustedCert() bool {
	return a.Host != "" && a.HTTPSOnly && !a.TLS
}

// Options are the settings the service needs beyond its dependencies.
type Options struct {
	// BackupS3 is where database backups are written; nil keeps them on a
	// volume beside each database. BackupToolImage uploads and downloads
	// them, DefaultBackupToolImage when empty, and BackupCheckInterval is how
	// often finished backup jobs are settled and due ones started. OnBackupFailed
	// is called once when a scheduled backup fails. See backup.go.
	BackupS3            *backup.S3
	BackupToolImage     string
	BackupCheckInterval time.Duration
	OnBackupFailed      func(ctx context.Context, failure BackupFailure)

	// Keeper seals secret variables. Left nil, secrets are refused rather than
	// stored readable — a protection somebody asked for and did not get is
	// worse than one they were told they could not have.
	Keeper *secret.Keeper

	// AppDomain is the platform domain apps get hostnames under. Empty
	// switches per-app hostnames off.
	AppDomain string

	// WildcardTLS serves those hostnames over TLS from the ingress
	// controller's default certificate, which is taken to carry both
	// *.<AppDomain> and *.up.<AppDomain>.
	WildcardTLS bool

	// TCPProxyHost is the name TCP proxies are reached at. Empty switches
	// them off: there would be nothing to tell somebody to connect to.
	TCPProxyHost string

	// TCPProxyPortFirst and TCPProxyPortLast bound the ports a TCP proxy is
	// given, both included.
	TCPProxyPortFirst int32
	TCPProxyPortLast  int32

	// CertIssuer is the cluster-wide certificate issuer custom domains are
	// given certificates from. Empty means the install has none, and a custom
	// domain is served over plain HTTP.
	CertIssuer string

	// ReservedDomains are hostnames no app may claim, even under the app
	// domain. An app named "admin" would otherwise take admin.<app domain>
	// simply by being created first.
	ReservedDomains []string

	// PlatformZones and PlatformNames are where the install itself is
	// reached, as URLs or hostnames, so no app may bring them as custom
	// domains: zones with every name under them, names alone (see
	// domain.Reservations). The config says which is which; settings kept in
	// the database — the CNAME target, regions' edges, the registry — are
	// read when they are needed.
	PlatformZones []string
	PlatformNames []string

	// AllowedDomains are names, each with everything under it, that the
	// install's own names do not take from custom domains:
	// YACHT_RESERVED_DOMAINS_ALLOW. Never the app domain or ReservedDomains.
	AllowedDomains []string

	// Resolver proves a custom domain points here. Left nil, verification is
	// refused with a reason rather than silently failing.
	Resolver domain.Resolver

	// Builder turns a repository into an image, and Images says where that
	// image goes. Either left nil, building from a repository is listed as
	// unavailable with the reason rather than offered and failed.
	Builder Builder
	Images  Images

	// Manifests pins a mutable image reference before it can become a release.
	// Independent of Builder: image-sourced apps need it even on an install
	// that cannot build repositories itself.
	Manifests Manifests

	// DatabaseReleases says what PostgreSQL has released since the version a
	// database runs, and which security fixes it is without. Nil leaves the
	// database's version shown without saying whether it is the newest.
	DatabaseReleases DatabaseReleases

	// Buckets is the install's Garage, which Add › Bucket makes customers'
	// buckets on. Nil offers no buckets.
	Buckets *bucket.Garage

	// MaxConcurrentBuilds bounds claimed build operations across the install.
	// Zero takes the production default so tests and embedders stay safe.
	MaxConcurrentBuilds int32

	// MaxBuildLogBytes is how much of one build's output is kept. Zero takes
	// DefaultMaxBuildLogBytes.
	MaxBuildLogBytes int32

	// RolloutTimeout bounds verification after Kubernetes accepts an apply.
	// RolloutPollInterval exists so tests can exercise slow and failed rollouts
	// without sleeping on production intervals.
	RolloutTimeout      time.Duration
	RolloutPollInterval time.Duration

	// RolloutSettle is how long a new version must stay healthy, without a
	// restart, before its deploy succeeds. Zero takes the default; negative
	// is none, for tests whose orchestrator is healthy from the first look.
	RolloutSettle time.Duration

	// Waker is where a sleeping app's hostnames are routed: the engine's
	// waker, at an address the cluster reaches it on. Nil means this install
	// cannot wake an app, so none sleeps.
	Waker *orchestrator.WakerEndpoint

	// WakeTimeout bounds one wake, from asking for the pods to one of them
	// being ready. WakePollInterval is how often it looks, and
	// SleepCheckInterval how often idle apps are looked for — both settable
	// so tests need not wait on production intervals.
	WakeTimeout        time.Duration
	WakePollInterval   time.Duration
	SleepCheckInterval time.Duration

	// DefaultRegion is where a new app goes when nobody chooses, and where an
	// app made before regions existed is recorded: YACHT_DEFAULT_REGION.
	// Empty leaves it to the regions that are open.
	DefaultRegion string

	// Routes is told when an app's hostnames or region change, or a region's
	// edge does. Nil tells nobody.
	Routes RouteObserver

	// OnPanic is told of a panic in the service's background work, which is
	// logged whether or not anybody is told. See guard.Guard.
	OnPanic func(guard.Panic)

	// GitHub is the install's GitHub App. Nil means there is none: a
	// repository is a pasted URL, cloned anonymously, and nothing about
	// connecting GitHub is offered.
	GitHub *github.App

	// StageChanges saves a person's edits — variables, and the settings that
	// roll out — without deploying them. They collect until DeployStaged
	// ships them as one deployment, or DiscardStaged throws them away, the
	// way Railway's "N changes" bar does. Off, every save deploys at once,
	// which is what the engine did before and what its tests are written
	// against. See staged.go.
	StageChanges bool

	// PlatformVariablePrefix begins the names of the variables the platform
	// gives every app — its domains, its name, its project's. Empty is
	// DefaultPlatformVariablePrefix; a wrapper sets its own product's, so an
	// app reads DATAHURU_PUBLIC_DOMAIN rather than the engine's name for it.
	// See platform.go.
	PlatformVariablePrefix string

	// Admit is asked before every deploy is admitted, and may refuse it.
	// Nil admits every one. See admit.go.
	Admit AdmitFunc

	// Events is told when a deploy finishes and when an app is deleted, for
	// a project's webhooks. Nil tells nobody. See events.go.
	Events EventSink

	// SourceFetchURL is where a build fetches source uploaded by the CLI,
	// as the build pod reaches the engine: the engine's base URL and the
	// fetch path, since a build reaches the cluster's own ingress as it
	// reaches the internet. Empty leaves uploads off. MaxUploadBytes bounds
	// one archive; zero is DefaultMaxUploadBytes. See upload.go.
	SourceFetchURL string
	MaxUploadBytes int64

	// Outbound is the operator's allowed and refused addresses for what the
	// engine reaches on a tenant's behalf: the branch picker's ls-remote, here.
	// Nil is the rule alone (see package egress).
	Outbound *egress.Policy
}

// Service manages app lifecycle.
type Service struct {
	pool *pgxpool.Pool
	q    *dbgen.Queries
	orch orchestrator.Orchestrator
	log  *slog.Logger
	opts Options
	// guard runs what the service starts in the background, so a panic in it
	// ends that work and not the process.
	guard guard.Guard

	builder   Builder
	images    Images
	manifests Manifests
	buckets   *bucket.Garage

	// pushBackoff spaces out asking about a queued push the wrapper's Admit
	// could not decide on. See admitPendingPushes.
	pushBackoff pushBackoff

	// gh is the install's GitHub App, nil when it has none.
	gh *github.App

	// resolver proves a custom domain points here. Nil leaves verification
	// unavailable rather than failing oddly — an install with no DNS access
	// cannot prove a claim, and should say so.
	resolver domain.Resolver

	// keeper seals secret variables. Nil when no key is configured, which is
	// why every use goes through Configured() rather than a nil check.
	keeper *secret.Keeper

	// lockSlots bounds the connections held by session locks; see
	// withSessionLock. Nil, as in a Service with no pool, is no bound.
	lockSlots chan struct{}

	// room is the cluster's machines, read at most every roomTTL, for
	// admission and for the pages that show the install's capacity.
	room *roomSource

	// limits is where buckets' limits are set, the bucket store; nil with
	// none. disk is its room for objects, read afresh whenever limits are
	// set and shown to the pages as last read.
	limits bucketStore
	disk   *diskSource

	// refusals is the capacity refusals still being recorded, so a test can
	// wait for them rather than poll.
	refusals sync.WaitGroup

	// wakes is the wakes in flight in this process, one per app, shared by
	// every request for it; wakeWG lets a test wait for them to finish.
	wakesMu sync.Mutex
	wakes   map[uuid.UUID]*wakeCall
	wakeWG  sync.WaitGroup

	// privateNet is what the last private network pass wrote, so the next
	// writes only what changed. See privatenet.go.
	privateNet privateNetworkState

	// requestsUnknown is whether the last attempt to count requests failed,
	// so that a cluster that cannot be counted is logged once and not every
	// minute.
	requestsUnknown atomic.Bool

	// routesWG is the route notifications still being delivered, so a test
	// can wait for them.
	routesWG sync.WaitGroup

	// requestLog is where apps' HTTP logs are read from when the install
	// keeps them, and requestLogRetention how long it does; nil reads the
	// ingress controller's pod. See UseRequestLog.
	requestLog          RequestLog
	requestLogRetention time.Duration

	// dbVersions is the version each database release runs, tagDigests
	// what an image tag named when last asked, and tagLists the tags each
	// image repository had. See database_release.go.
	dbVersionsMu sync.Mutex
	dbVersions   map[uuid.UUID]string
	tagDigests   map[string]tagDigest
	tagLists     map[string]tagList
}

// NewService wires the store and the orchestrator together.
func NewService(
	pool *pgxpool.Pool, orch orchestrator.Orchestrator, log *slog.Logger, opts Options,
) *Service {
	if log == nil {
		log = slog.Default()
	}
	if opts.MaxConcurrentBuilds == 0 {
		opts.MaxConcurrentBuilds = 2
	}
	if opts.MaxBuildLogBytes <= 0 {
		opts.MaxBuildLogBytes = DefaultMaxBuildLogBytes
	}
	if opts.RolloutTimeout == 0 {
		opts.RolloutTimeout = 10 * time.Minute
	}
	if opts.RolloutPollInterval == 0 {
		opts.RolloutPollInterval = time.Second
	}
	if opts.RolloutSettle == 0 {
		opts.RolloutSettle = DefaultRolloutSettle
	}
	if opts.WakeTimeout == 0 {
		opts.WakeTimeout = DefaultWakeTimeout
	}
	if opts.WakePollInterval == 0 {
		opts.WakePollInterval = 500 * time.Millisecond
	}
	if opts.SleepCheckInterval == 0 {
		opts.SleepCheckInterval = DefaultSleepCheckInterval
	}
	if opts.PlatformVariablePrefix == "" {
		opts.PlatformVariablePrefix = DefaultPlatformVariablePrefix
	}
	s := &Service{
		pool: pool, q: dbgen.New(pool), orch: orch, log: log, opts: opts,
		guard:  guard.Guard{Log: log, OnPanic: opts.OnPanic},
		keeper: opts.Keeper, resolver: opts.Resolver,
		builder: opts.Builder, images: opts.Images, manifests: opts.Manifests, buckets: opts.Buckets,
		gh:   opts.GitHub,
		room: newRoomSource(orch, log), disk: newDiskSource(nil, log),
		wakes:     map[uuid.UUID]*wakeCall{},
		lockSlots: lockSlots(pool),
	}
	// Only a store that is there: a nil Garage in the interface would be a
	// store that is not nil.
	if opts.Buckets != nil {
		s.limits, s.disk = opts.Buckets, newDiskSource(opts.Buckets.Disk, log)
	}
	return s
}

// EnsureOwner makes sure the owner row exists, so app inserts have a parent.
func (s *Service) EnsureOwner(ctx context.Context, id, displayName, email string) error {
	_, err := s.q.CreateTeamRow(ctx, dbgen.CreateTeamRowParams{
		ID: id, DisplayName: displayName, Email: email,
	})
	if err != nil {
		return fmt.Errorf("app: ensure owner: %w", err)
	}
	return nil
}

// CreateInput describes a new workload.
type CreateInput struct {
	// Source decides what the app is. Empty means an image the person chose,
	// which is what every app was before sources existed.
	Source Source

	// Environment and Service put the app in an environment beside
	// production, as that environment's copy of a service. Empty is
	// production, and the app's own name as its service.
	Environment string
	Service     string

	// Variables are written with the app, in its transaction, so its first
	// deploy has them: secrets sealed, references kept as written. For an
	// environment's copy of a service, which has to start the way the
	// original runs rather than be configured after its first deploy.
	Variables []VariableInput

	// Settings is an app whose runtime settings this one starts with —
	// health check, commands, schedule, restarts, build — for the same
	// reason. Its image, repository and variables are not taken from it.
	Settings *App

	// ProjectID is the canvas this app is drawn on. Zero leaves it unassigned,
	// and the next read of the team's projects adopts it into the default one —
	// which is what a create that never mentioned a project wants.
	ProjectID uuid.UUID

	// Repo is where to build from, for SourceGit. Ignored by every other
	// source: an image nobody builds has no repository to name.
	Repo Repo

	// Empty is Railway's Empty Service: a service with nothing to run yet,
	// built from source somebody uploads with the CLI's up, or from a
	// repository connected later. No repository is asked for and nothing is
	// deployed until one of those arrives.
	Empty bool

	// Region is where the app lives, on an install with regions. Empty is the
	// default region. It has to be open to new apps and have a machine ready;
	// on an install with no regions it has to be empty.
	Region string

	Name     string
	Image    string
	Replicas int32
	Port     int32
	Env      map[string]string

	CPURequest    string
	CPULimit      string
	MemoryRequest string
	MemoryLimit   string
}

// UpdateInput is what a person may change about an app after creating it.
//
// These had no way to be changed at all. An app's image, its port, what it is
// allowed to consume, whether it is reachable, and where it builds from were
// all decided once at create and then frozen — so changing an image tag meant
// deleting the app and starting over, taking its domains and its history with
// it.
//
// Not replicas: scaling has its own path because it has its own rule about
// storage. Not the health probe or the routing toggles: those already have
// forms shaped to what they mean.
type UpdateInput struct {
	Image string
	Port  int32

	CPURequest    string
	CPULimit      string
	MemoryRequest string
	MemoryLimit   string

	// Internal stops routing the app's hostnames, which it keeps for when it
	// is made public again.
	Internal bool

	// Repo is where a Git app builds from. Changing it does not rebuild —
	// the next deploy uses it — so it is the one field here that does not
	// roll the workload.
	Repo Repo

	// StartCommand and PreDeployCommand are the app's deploy commands. Here
	// rather than on a form of their own because they roll out like the
	// image does: a new start command is a new release, and so is a new
	// pre-deploy command, which runs before that release starts.
	StartCommand     string
	PreDeployCommand string

	// CronSchedule, RestartPolicy, RestartMaxRetries and
	// HealthTimeoutSeconds are the rest of the Deploy section, and roll out
	// like the commands do. An empty RestartPolicy is RestartOnFailure.
	CronSchedule         string
	RestartPolicy        orchestrator.RestartPolicy
	RestartMaxRetries    int32
	HealthTimeoutSeconds int32

	// DockerfilePath and WatchPaths are the Build section. Like Repo, they
	// decide what the next build does and roll nothing out themselves.
	DockerfilePath string
	WatchPaths     []string
}

// Validate checks an update against the same bounds a create is held to.
//
// Written against the same limits as CreateInput.Validate rather than sharing
// one function, because the two disagree on purpose: an update has no name to
// check, and an empty image on a Git app is not missing — it is the build's to
// fill in.
func (in UpdateInput) Validate(source Source) error {
	switch {
	case in.Port < 0 || in.Port > 65535:
		return errors.New("port must be between 0 and 65535")
	case source != SourceGit && in.Image == "":
		return errors.New("image is required")
	case len(in.StartCommand) > maxCommandLength:
		return fmt.Errorf("the start command must be at most %d characters", maxCommandLength)
	case len(in.PreDeployCommand) > maxCommandLength:
		return fmt.Errorf("the pre-deploy command must be at most %d characters", maxCommandLength)
	case in.RestartMaxRetries < 0 || in.RestartMaxRetries > maxRestartRetries:
		return fmt.Errorf("max restart retries must be between 0 and %d", maxRestartRetries)
	case in.HealthTimeoutSeconds < 0 || in.HealthTimeoutSeconds > orchestrator.MaxHealthTimeoutSeconds:
		return fmt.Errorf("the healthcheck timeout must be between 0 and %d seconds",
			orchestrator.MaxHealthTimeoutSeconds)
	}
	if err := orchestrator.ValidateSchedule(strings.TrimSpace(in.CronSchedule)); err != nil {
		return err
	}
	if err := orchestrator.ValidateRestartPolicy(in.RestartPolicy); err != nil {
		return err
	}
	if err := validateDockerfilePath(in.DockerfilePath); err != nil {
		return err
	}
	if err := validateResources(in.CPURequest, in.CPULimit, in.MemoryRequest, in.MemoryLimit); err != nil {
		return err
	}
	return validateWatchPaths(in.WatchPaths)
}

// maxRestartRetries is the most restarts a policy may allow, as the store
// bounds it.
const maxRestartRetries = 100

// maxCommandLength is the longest deploy command the store keeps; see the
// migration that added them.
const maxCommandLength = 4096

// Update changes an app and rolls it out.
//
// The image of a Git app is refused rather than accepted and overwritten: it is
// whatever its last build produced, and the next build will replace anything
// typed here. Silently discarding somebody's input is worse than saying no.
func (s *Service) Update(ctx context.Context, ownerID, name string, in UpdateInput) (App, error) {
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return App{}, err
	}
	if !a.Source.Workload() {
		return App{}, ErrNoWorkload
	}
	if err := in.Validate(a.Source); err != nil {
		return App{}, err
	}

	image := in.Image
	if a.Source == SourceGit {
		// Held at whatever the build set, including the pending placeholder on
		// an app that has never built.
		image = a.Image
		if in.Image != "" && in.Image != a.Image {
			return App{}, errors.New(
				"app: this app's image comes from its build — change the repository " +
					"or deploy again rather than setting an image by hand")
		}
	}

	// A repository chosen through the GitHub App is stored at the URL its
	// name gives: the one already stored when the choice has not changed,
	// and GitHub's answer when it has, which is also where the team's access
	// to it is checked.
	if in.Repo.GitHub.Set() {
		if in.Repo.GitHub == a.Repo.GitHub {
			in.Repo.URL = a.Repo.URL
		} else if in.Repo, err = s.resolveGitHubRepo(ctx, ownerID, in.Repo.Normalise()); err != nil {
			return App{}, err
		}
	}
	sourceChanged := in.Repo.GitHub != a.Repo.GitHub

	// A change that will roll out is a deploy, asked about before the
	// transaction below takes the team's quota and the app: refused, the
	// settings stay as they were. What it would roll out is worked out here
	// from what the write below stores.
	if next := a.updatedBy(in, image); RollsOut(a, next) && next.Image != PendingImage && !s.opts.StageChanges {
		if ctx, err = s.askAdmission(ctx, admitRequest(next, AdmitUpdate)); err != nil {
			return App{}, err
		}
	}

	// Limits are what the quota counts, so they are checked and written in one
	// transaction, the way Scale checks replicas. Only the limits: requests
	// are what the scheduler reserves, but a limit is what a container may
	// actually take from its neighbours.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return App{}, fmt.Errorf("app: begin update: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op once committed
	q := s.q.WithTx(tx)

	if err := s.admit(ctx, q, ownerID, quotaChange{
		Changed: a.ID, Reshape: func(sh shape) shape {
			sh.CPULimit, sh.MemoryLimit = in.CPULimit, in.MemoryLimit
			return sh
		},
	}); err != nil {
		return App{}, err
	}
	row, err := q.UpdateApp(ctx, dbgen.UpdateAppParams{
		OwnerID:       ownerID,
		ID:            a.ID,
		Image:         image,
		Port:          in.Port,
		CpuRequest:    in.CPURequest,
		CpuLimit:      in.CPULimit,
		MemoryRequest: in.MemoryRequest,
		MemoryLimit:   in.MemoryLimit,
		Internal:      in.Internal,
		RepoUrl:       in.Repo.URL,
		RepoBranch:    in.Repo.Branch,
		RepoSubdir:    in.Repo.Subdir,
		// Trimmed, so a command that is only whitespace is no command at
		// all rather than one that runs a shell with nothing to do.
		StartCommand:     strings.TrimSpace(in.StartCommand),
		PreDeployCommand: strings.TrimSpace(in.PreDeployCommand),
		CronSchedule:     strings.TrimSpace(in.CronSchedule),
		RestartPolicy:    string(cmp.Or(in.RestartPolicy, orchestrator.RestartOnFailure)),
		// A retry count belongs to on-failure alone; kept for the others it
		// would come back, unasked, the day somebody switches back.
		RestartMaxRetries:    restartRetriesFor(in.RestartPolicy, in.RestartMaxRetries),
		HealthTimeoutSeconds: in.HealthTimeoutSeconds,
		DockerfilePath:       cleanDockerfilePath(in.DockerfilePath),
		WatchPaths:           cleanWatchPaths(in.WatchPaths),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return App{}, fmt.Errorf("app: update: %w", err)
	}
	unchanged := err != nil
	if sourceChanged {
		// Its own write, because the choice can change while the URL stays
		// the same — the same repository through another installation — and
		// because choosing again is what resumes a paused app.
		ref := in.Repo.GitHub
		params := dbgen.SetAppGitHubSourceParams{OwnerID: ownerID, ID: a.ID}
		if ref.Set() {
			params.InstallationID, params.RepoID = &ref.InstallationID, &ref.RepoID
		}
		if err := q.SetAppGitHubSource(ctx, params); err != nil {
			return App{}, fmt.Errorf("app: record the GitHub repository: %w", err)
		}
		if row, err = q.GetAppByID(ctx, dbgen.GetAppByIDParams{OwnerID: ownerID, ID: a.ID}); err != nil {
			return App{}, fmt.Errorf("app: update: %w", err)
		}
	} else if unchanged {
		return a, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return App{}, fmt.Errorf("app: commit update: %w", err)
	}
	updated := toApp(row)

	// Carried across because UpdateApp does not select them and apply reads
	// them off the App it is handed.
	updated.Volumes, updated.Variables = a.Volumes, a.Variables

	// A port cleared or an app made internal stops routing its addresses; the
	// reverse routes them again.
	if updated.Internal != a.Internal || (updated.Port == 0) != (a.Port == 0) {
		s.notifyRoutes(RouteChange{Kind: RouteChangeApp, OwnerID: ownerID, AppID: a.ID, App: a.Name})
	}

	// A repository change alone reaches no cluster: it decides what the next
	// build reads. Recording a deployment for it would put a rollout in the
	// history that never happened.
	if !RollsOut(a, updated) {
		s.log.Info("app updated", slog.String("app", name), slog.String("change", "repo"))
		return updated, nil
	}
	if updated.Image == PendingImage {
		return updated, nil
	}
	// Saved, and left for the next deploy to carry. The release the app is
	// running still has the old values, which is what StagedChanges compares
	// against to say what is waiting.
	if s.opts.StageChanges {
		s.log.Info("app update staged", slog.String("app", name),
			slog.String("change", updateReason(a, updated)))
		return updated, nil
	}

	err = s.deployCurrentRelease(ctx, ownerID, updated, updateReason(a, updated))
	if err != nil {
		return App{}, err
	}
	s.log.Info("app updated", slog.String("app", name),
		slog.String("change", updateReason(a, updated)))
	return updated, nil
}

// RollsOut reports whether a change reaches the cluster.
//
// The port and the internal flag are here because they change the Service and
// the Ingress as well as the Deployment — a port change that only rewrote the
// container's port would leave the Service routing to nothing.
//
// The pre-deploy command is here although it changes nothing the workload
// runs, because it belongs to the release: saving one is how somebody runs it,
// and a save that recorded it for "the next deploy" would leave them to find
// out how to make a deploy happen.
func RollsOut(before, after App) bool {
	return before.Image != after.Image ||
		before.StartCommand != after.StartCommand ||
		before.PreDeployCommand != after.PreDeployCommand ||
		before.CronSchedule != after.CronSchedule ||
		before.RestartPolicy != after.RestartPolicy ||
		before.RestartMaxRetries != after.RestartMaxRetries ||
		before.HealthTimeoutSeconds != after.HealthTimeoutSeconds ||
		before.Port != after.Port ||
		before.Internal != after.Internal ||
		before.CPURequest != after.CPURequest ||
		before.CPULimit != after.CPULimit ||
		before.MemoryRequest != after.MemoryRequest ||
		before.MemoryLimit != after.MemoryLimit
}

// updateReason names what changed, for the deployment's own record.
//
// A history of rows all saying "update" answers nothing three weeks later; the
// question somebody actually has is which change broke it.
func updateReason(before, after App) string {
	var parts []string
	if before.Image != after.Image {
		parts = append(parts, "image:"+after.Image)
	}
	if before.Port != after.Port {
		parts = append(parts, fmt.Sprintf("port:%d", after.Port))
	}
	if before.Internal != after.Internal {
		parts = append(parts, fmt.Sprintf("internal:%t", after.Internal))
	}
	if before.CPURequest != after.CPURequest || before.CPULimit != after.CPULimit ||
		before.MemoryRequest != after.MemoryRequest || before.MemoryLimit != after.MemoryLimit {
		parts = append(parts, "resources")
	}
	if before.StartCommand != after.StartCommand {
		parts = append(parts, "start command")
	}
	if before.PreDeployCommand != after.PreDeployCommand {
		parts = append(parts, "pre-deploy command")
	}
	if before.CronSchedule != after.CronSchedule {
		parts = append(parts, "schedule")
	}
	if before.RestartPolicy != after.RestartPolicy || before.RestartMaxRetries != after.RestartMaxRetries {
		parts = append(parts, "restart policy")
	}
	if before.HealthTimeoutSeconds != after.HealthTimeoutSeconds {
		parts = append(parts, "healthcheck timeout")
	}
	if len(parts) == 0 {
		return "update"
	}
	return strings.Join(parts, " ")
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Validate checks the input before anything is written or applied.
func (in CreateInput) Validate() error {
	switch {
	case in.Name == "":
		return errors.New("name is required")
	case len(in.Name) > 40:
		return errors.New("name must be at most 40 characters")
	case !nameRE.MatchString(in.Name):
		return errors.New("name must be lowercase letters, numbers and dashes")
	case in.Name == SharedScope:
		// ${{shared.KEY}} is a project's shared variable. An app with this
		// name would make every such reference mean two things.
		return errors.New(`"shared" is reserved for a project's shared variables — choose another name`)
	case in.Image == "":
		return errors.New("image is required")
	case in.Replicas < 0 || in.Replicas > 50:
		return errors.New("replicas must be between 0 and 50")
	case in.Port < 0 || in.Port > 65535:
		return errors.New("port must be between 0 and 65535")
	}
	return validateResources(in.CPURequest, in.CPULimit, in.MemoryRequest, in.MemoryLimit)
}

// Create stores the app, its first immutable release, and a deployment
// operation in one transaction. The cluster is touched only after that commit,
// through the same durable stage machine as every later deployment.
func (s *Service) Create(ctx context.Context, ownerID string, in CreateInput) (App, error) {
	if in.Source == "" {
		in.Source = SourceImage
	}
	if in.Empty {
		// Built like a repository is, from whatever arrives first.
		in.Source, in.Repo, in.Image = SourceGit, Repo{}, PendingImage
	}
	if err := s.placeInEnvironment(ctx, ownerID, &in); err != nil {
		return App{}, err
	}
	blueprint, err := BlueprintForWith(in.Source, s.Capabilities(ctx))
	if err != nil {
		return App{}, err
	}

	// A source that names its own image supplies it; only a plain image asks
	// the person for one, which is why validation runs after this rather than
	// before.
	if blueprint.Image != "" {
		in.Image = blueprint.Image
		in.Port = blueprint.Port
	}
	// And the memory its engine needs, unless the person chose some: written
	// on the app, so the settings show it and the quota counts it.
	in.MemoryRequest = cmp.Or(in.MemoryRequest, blueprint.MemoryRequest)
	in.MemoryLimit = cmp.Or(in.MemoryLimit, blueprint.MemoryLimit)
	// Nothing runs for a bucket, so nothing is counted for it either: no
	// replicas, no port.
	if !in.Source.Workload() {
		in.Replicas, in.Port = 0, 0
	}

	// A repository is built into an image, so the app starts with a
	// placeholder that is replaced by the first successful build. Validating
	// the repository here means a URL nobody could clone is refused at the
	// form rather than several minutes into a build.
	if in.Source == SourceGit {
		in.Repo = in.Repo.Normalise()
		// A repository chosen through the GitHub App is stored by the URL
		// GitHub gives its name, whatever was typed beside it.
		if in.Repo.GitHub.Set() {
			if in.Repo, err = s.resolveGitHubRepo(ctx, ownerID, in.Repo); err != nil {
				return App{}, err
			}
		}
		switch {
		case !in.Repo.Set() && !in.Empty:
			return App{}, errors.New("app: a repository URL is required")
		case in.Repo.Set():
			if err := in.Repo.Validate(); err != nil {
				return App{}, err
			}
		}
		if in.Image == "" {
			in.Image = PendingImage
		}
	}
	if err := in.Validate(); err != nil {
		return App{}, err
	}

	// A workload's first deploy is admitted here, before anything is minted
	// or written. A bucket runs nothing, and an empty service deploys nothing
	// until its first upload, which is asked about then.
	if !in.Empty && in.Source.Workload() {
		if ctx, err = s.askAdmission(ctx, AdmitRequest{
			OwnerID:     ownerID,
			App:         in.Name,
			ProjectID:   in.ProjectID,
			Environment: cmp.Or(in.Environment, DefaultEnvironment),
			Region:      in.Region,
			Trigger:     AdmitCreate,
			Replicas:    in.Replicas,
		}); err != nil {
			return App{}, err
		}
	}

	namespace := Namespace(ownerID, in.Name)

	// Minted before the transaction so a failure here writes nothing. The
	// value exists once, in the Secret it is sealed into — there is no path
	// that shows it again.
	generated := make(map[string]string, len(blueprint.GeneratedSecrets))
	for _, key := range blueprint.GeneratedSecrets {
		value, err := generatedSecret()
		if err != nil {
			return App{}, err
		}
		generated[key] = value
	}
	if len(generated) > 0 && !s.keeper.Configured() {
		return App{}, fmt.Errorf("%w (%s keeps its credentials as secrets)",
			ErrNoSecretKey, blueprint.Label)
	}

	// A bucket is made on the store before the transaction, as a generated
	// password is minted, and taken back if the transaction does not commit:
	// a bucket nothing records is one nobody can see, empty or delete.
	var made *bucketMade
	committed := false
	if in.Source == SourceBucket {
		if made, err = s.makeBucket(ctx, in.Name); err != nil {
			return App{}, err
		}
		in.Variables = append(made.variables, in.Variables...)
		defer func() {
			if !committed {
				s.unmakeBucket(made.created)
			}
		}()
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return App{}, fmt.Errorf("app: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op once committed

	q := s.q.WithTx(tx)

	// The region before anything is counted, since the room a new app needs
	// is in the region it goes to.
	views, err := s.regionView(ctx, q)
	if err != nil {
		return App{}, err
	}
	region, err := views.resolveNew(in.Region)
	if err != nil {
		return App{}, err
	}

	// First in the transaction, so the quota row stays locked until this app
	// is committed and a create racing this one counts it. Storage the source
	// brings is counted with the app: a database refused for its volume after
	// the app row exists would be half a database.
	change := quotaChange{Region: region, Added: []shape{{
		Replicas: in.Replicas, CPULimit: in.CPULimit, MemoryLimit: in.MemoryLimit,
	}}}
	if blueprint.Volume != nil {
		change.Storage = blueprint.Volume.SizeBytes
	}
	if err := s.admit(ctx, q, ownerID, change); err != nil {
		return App{}, err
	}

	row, err := q.CreateApp(ctx, dbgen.CreateAppParams{
		OwnerID:       ownerID,
		Name:          in.Name,
		Namespace:     namespace,
		Image:         in.Image,
		Replicas:      in.Replicas,
		Port:          in.Port,
		Source:        string(in.Source),
		Internal:      blueprint.Internal,
		CpuRequest:    in.CPURequest,
		CpuLimit:      in.CPULimit,
		MemoryRequest: in.MemoryRequest,
		MemoryLimit:   in.MemoryLimit,
		ProjectID:     pgUUID(in.ProjectID),
		RepoUrl:       in.Repo.URL,
		RepoBranch:    in.Repo.Branch,
		RepoSubdir:    in.Repo.Subdir,
		Region:        regionPtr(region),
	})
	if err != nil {
		if isUniqueViolation(err) {
			return App{}, ErrNameTaken
		}
		return App{}, fmt.Errorf("app: create: %w", err)
	}

	if in.Repo.GitHub.Set() {
		ref := in.Repo.GitHub
		if err := q.SetAppGitHubSource(ctx, dbgen.SetAppGitHubSourceParams{
			OwnerID: ownerID, ID: row.ID,
			InstallationID: &ref.InstallationID, RepoID: &ref.RepoID,
		}); err != nil {
			return App{}, fmt.Errorf("app: record the GitHub repository: %w", err)
		}
		row.GithubInstallationID, row.GithubRepoID = &ref.InstallationID, &ref.RepoID
	}
	// Its environment and service, and the settings it starts with, in the
	// same transaction: the release recorded below is made from this row.
	env := strings.TrimSpace(in.Environment)
	if env == "" {
		env = DefaultEnvironment
	}
	service := strings.TrimSpace(in.Service)
	if service == "" {
		service = in.Name
	}
	if env != row.Environment || service != row.Service {
		if err := q.SetAppEnvironment(ctx, dbgen.SetAppEnvironmentParams{
			OwnerID: ownerID, ID: row.ID, Environment: env, Service: service,
		}); err != nil {
			if isUniqueViolation(err) {
				return App{}, fmt.Errorf("%w: %s already has a service called %s", ErrNameTaken, env, service)
			}
			return App{}, fmt.Errorf("app: record the environment: %w", err)
		}
		row.Environment, row.Service = env, service
	}
	if from := in.Settings; from != nil {
		if row, err = s.copySettings(ctx, q, row, *from); err != nil {
			return App{}, err
		}
	}
	created := toApp(row)

	if made != nil {
		if err := q.InsertBucket(ctx, dbgen.InsertBucketParams{
			AppID: created.ID, OwnerID: ownerID, GarageID: made.created.ID, Name: made.created.Name,
			KeyID: made.created.KeyID, SealedSecret: made.sealed,
		}); err != nil {
			return App{}, fmt.Errorf("app: record the bucket: %w", err)
		}
	}

	// The source's own settings first, so anything the person typed with the
	// same name wins rather than being silently overridden by a default.
	for key, value := range blueprint.Env {
		if _, err := q.UpsertVariable(ctx, dbgen.UpsertVariableParams{
			OwnerID: ownerID, AppID: created.ID, Key: key, Value: value,
		}); err != nil {
			return App{}, fmt.Errorf("app: create variable %s: %w", key, err)
		}
	}
	for key, value := range generated {
		sealed, err := s.keeper.Seal(value)
		if err != nil {
			return App{}, err
		}
		if _, err := q.UpsertVariable(ctx, dbgen.UpsertVariableParams{
			OwnerID: ownerID, AppID: created.ID, Key: key, Sealed: sealed, Secret: true,
		}); err != nil {
			return App{}, fmt.Errorf("app: create secret %s: %w", key, err)
		}
	}
	// The same password under each further name the engine's clients read,
	// sealed like the original: it is the same secret, and a copy stored
	// readable would be the original stored readable.
	for _, key := range blueprint.PasswordKeys {
		sealed, err := s.keeper.Seal(generated[blueprint.GeneratedSecrets[0]])
		if err != nil {
			return App{}, err
		}
		if _, err := q.UpsertVariable(ctx, dbgen.UpsertVariableParams{
			OwnerID: ownerID, AppID: created.ID, Key: key, Sealed: sealed, Secret: true,
		}); err != nil {
			return App{}, fmt.Errorf("app: create secret %s: %w", key, err)
		}
	}
	// Where other apps reach it. Not secret, and plain so the variables tab
	// shows it: an address is what somebody copies into a client.
	for _, key := range blueprint.HostKeys {
		if _, err := q.UpsertVariable(ctx, dbgen.UpsertVariableParams{
			OwnerID: ownerID, AppID: created.ID, Key: key, Value: created.PrivateHost(),
		}); err != nil {
			return App{}, fmt.Errorf("app: create variable %s: %w", key, err)
		}
	}
	// The address other apps use, sealed because it carries the password.
	if blueprint.ConnectionKey != "" {
		conn := fmt.Sprintf(blueprint.ConnectionTemplate,
			generated[blueprint.GeneratedSecrets[0]],
			created.PrivateHost())
		sealed, err := s.keeper.Seal(conn)
		if err != nil {
			return App{}, err
		}
		if _, err := q.UpsertVariable(ctx, dbgen.UpsertVariableParams{
			OwnerID: ownerID, AppID: created.ID,
			Key: blueprint.ConnectionKey, Sealed: sealed, Secret: true,
		}); err != nil {
			return App{}, fmt.Errorf("app: create connection string: %w", err)
		}
	}
	// Storage the source brings with it. A database with no data directory is
	// not one somebody has to finish setting up; it is one that has not been
	// deployed.
	if blueprint.Volume != nil {
		// From the region's StorageClass, recorded on the volume: what keeps a
		// replicated volume's copies on the region's machines.
		class, err := regionStorageClass(ctx, q, region)
		if err != nil {
			return App{}, err
		}
		if _, err := q.CreateVolume(ctx, dbgen.CreateVolumeParams{
			OwnerID: ownerID, AppID: created.ID,
			Name:      blueprint.Volume.Name,
			MountPath: blueprint.Volume.MountPath,
			SizeBytes: blueprint.Volume.SizeBytes,
			Class:     class,
		}); err != nil {
			return App{}, fmt.Errorf("app: create volume: %w", err)
		}
	}

	// In the same transaction as the app row. An app whose variables half
	// arrived is one that starts missing configuration it was told to have.
	for key, value := range in.Env {
		v := VariableInput{Key: strings.TrimSpace(key), Value: value}
		if err := v.Validate(); err != nil {
			return App{}, fmt.Errorf("app: variable %q: %w", key, err)
		}
		if _, err := q.UpsertVariable(ctx, dbgen.UpsertVariableParams{
			OwnerID: ownerID, AppID: created.ID, Key: v.Key, Value: v.Value,
		}); err != nil {
			return App{}, fmt.Errorf("app: create variable %s: %w", v.Key, err)
		}
	}

	// Variables given whole, secrets among them, for a copy that has to start
	// configured. Written last, so one with the same name as a source's
	// default replaces it, as a person's would.
	for _, v := range in.Variables {
		v.Key = strings.TrimSpace(v.Key)
		if err := v.Validate(); err != nil {
			return App{}, fmt.Errorf("app: variable %q: %w", v.Key, err)
		}
		params := dbgen.UpsertVariableParams{OwnerID: ownerID, AppID: created.ID, Key: v.Key, Secret: v.Secret}
		if v.Secret {
			if !s.keeper.Configured() {
				return App{}, ErrNoSecretKey
			}
			sealed, err := s.keeper.Seal(v.Value)
			if err != nil {
				return App{}, err
			}
			params.Sealed = sealed
		} else {
			params.Value = v.Value
		}
		if _, err := q.UpsertVariable(ctx, params); err != nil {
			return App{}, fmt.Errorf("app: create variable %s: %w", v.Key, err)
		}
	}

	// No hostname. An app is public because somebody pressed Generate Domain,
	// not because it exists: that is Railway's rule, and the right one — a
	// worker, an API meant for other apps, a repository deployed to see
	// whether it builds, none of them should be on the internet merely for
	// having a port. A template that knows its app is a website asks for one
	// after the app exists; see DeployTemplateIn.

	// An empty service has nothing to deploy: its first deploy is the first
	// upload, or the first build of a repository connected to it.
	// Nor has a bucket, ever.
	if !in.Empty && in.Source.Workload() {
		if err := s.admitInitialDeploy(ctx, q, ownerID, created); err != nil {
			return App{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return App{}, fmt.Errorf("app: commit: %w", err)
	}
	committed = true
	if made != nil {
		// Its limit, before anything is put in it, and every other
		// bucket's, whose part of the store's free room it now shares.
		s.limitBuckets(ctx, false)
	}

	s.log.Info("app created",
		slog.String("owner", ownerID),
		slog.String("name", created.Name),
		slog.String("namespace", created.Namespace),
		slog.String("region", region))
	s.notifyRoutes(RouteChange{Kind: RouteChangeApp, OwnerID: ownerID, AppID: created.ID, App: created.Name})
	return created, nil
}

// admitInitialDeploy writes a new app's first deployment on the create's
// transaction.
//
// Admitted like every later deployment. Nothing calls the cluster while the
// transaction is open, and neither an image app nor a Git app can claim
// success before the stage worker proves its rollout.
func (s *Service) admitInitialDeploy(ctx context.Context, q *dbgen.Queries, ownerID string, created App) error {
	// Create asked before its transaction; this is the net for a caller that
	// did not.
	if _, err := s.askAdmission(ctx, admitRequest(created, AdmitCreate)); err != nil {
		return err
	}
	var release Release
	if created.Source != SourceGit {
		var err error
		if release, err = s.createRelease(ctx, q, created, ""); err != nil {
			return err
		}
	}
	deploy, err := q.CreateDeployment(ctx, dbgen.CreateDeploymentParams{
		OwnerID: ownerID, AppID: created.ID, Image: created.Image,
		Revision: "initial", Status: DeployRunning, Trigger: "initial",
		ActorKind: "user", ReleaseID: pgUUID(release.ID),
	})
	if err != nil {
		return fmt.Errorf("app: record deployment: %w", err)
	}
	var initialRelease *uuid.UUID
	if release.ID != uuid.Nil {
		initialRelease = &release.ID
	}
	_, err = s.enqueueOperation(
		ctx, q, ownerID, created.ID, deploy.ID, initialRelease, created.Source == SourceGit,
	)
	return err
}

// apply ensures the namespace and converges the workload.
//
// The managed hostname is reconciled here rather than only at create, so an
// app domain change moves each app's URL the next time it is applied. Rewriting
// every app at startup would put a config typo in the path of the whole
// install at once.
//
// q is the caller's handle on the store: Create passes its transaction so the
// reconcile reads the app row it has not committed yet, everything else passes
// the pool.
func (s *Service) apply(ctx context.Context, q *dbgen.Queries, a App) error {
	// Before anything reaches the cluster: not even a namespace for a bucket.
	if !a.Source.Workload() {
		return nil
	}
	if a.Image == PendingImage {
		return s.applyRelease(ctx, q, a, nil)
	}
	if a.ActiveReleaseID == nil {
		return fmt.Errorf("%w for %s", ErrNoBaselineRelease, a.Name)
	}
	row, err := q.GetAppRelease(ctx, dbgen.GetAppReleaseParams{
		OwnerID: a.OwnerID, AppID: a.ID, ID: *a.ActiveReleaseID,
	})
	if err != nil {
		return fmt.Errorf("app: read active release: %w", err)
	}
	release := toRelease(row)
	return s.applyRelease(ctx, q, a, &release)
}

// applyRelease is the single workload-write sink. Operation workers pass a
// candidate release; the app reconciler passes the authoritative active
// release. Request mutations never call it directly.
func (s *Service) applyRelease(
	ctx context.Context, q *dbgen.Queries, a App, release *Release,
) error {
	if err := s.ensureNamespace(ctx, a); err != nil {
		return err
	}

	effective := a
	if release != nil {
		effective = asReleased(a, *release)
	}
	hosts, err := s.reconcileHosts(ctx, q, effective)
	if err != nil {
		return err
	}
	proxyPort, err := s.tcpProxyPortFor(ctx, q, effective)
	if err != nil {
		return err
	}

	// An app whose image has not been built yet gets its namespace and its
	// hostname and nothing else. Applying the placeholder would create a
	// Deployment that cannot pull, and Kubernetes would report that as
	// ImagePullBackOff — an error about the image name, for an app whose image
	// simply does not exist yet.
	if a.Image == PendingImage {
		return nil
	}

	// Read here rather than trusted from the caller's copy of the app: an
	// attach writes a row and then applies, and a stale slice would deploy the
	// workload without the storage that was just created for it.
	vols, err := s.volumesFor(ctx, q, a.ID)
	if err != nil {
		return err
	}

	if release == nil {
		return fmt.Errorf("%w for %s", ErrNoBaselineRelease, a.Name)
	}
	_, secrets, err := s.envFor(ctx, q, a.OwnerID, a.ID)
	if err != nil {
		return err
	}
	pool, err := teamPool(ctx, q, a.OwnerID)
	if err != nil {
		return err
	}
	// Only a recorded region places the pods. An app made before regions
	// existed runs where it always did until its region is recorded, and the
	// affinity then arrives with its next apply.
	target := s.cnameTarget(ctx)
	if edge := s.regionEdge(ctx, q, a.Region); edge.Host != "" {
		target = edge.Host
	}
	spec := release.AppSpec(ReleaseOverlays{
		Ref: a.Ref(), ConfigVersion: a.ConfigVersion,
		RegistryAuth: s.pullAuth(ctx, effective), Secrets: secrets,
		Volumes: volumeSpecs(vols), Hosts: hosts, TLSHosts: s.tlsHosts(hosts),
		IssuedHosts: s.issuedHosts(hosts), CertIssuer: s.opts.CertIssuer,
		HTTPSOnly:    a.HTTPSOnly && len(hosts) > 0,
		CNAMETarget:  cnameTargetFor(a, target),
		TCPProxyPort: proxyPort,
		Asleep:       a.Sleep.State == SleepAsleep,
		Waker:        s.wakerFor(a, hosts),
		Pool:         pool,
		Region:       a.Region,
	})
	s.addPlatformVariables(ctx, q, a, hosts, &spec)
	return s.orch.ApplyApp(ctx, spec)
}

// ensureNamespace makes the app's namespace somewhere a pod can run: there,
// labelled for pod security, with its LimitRange and its network isolation.
//
// Its own step, ahead of the apply, because the apply is not the first thing
// to run in it: a release with a pre-deploy command runs that first, and on a
// first deploy nothing else has made the namespace yet.
//
// Labelled with its project from the start, so the app's siblings, labelled
// the same way, reach it from its first deploy. Its siblings' names follow
// with the next private network pass, which the deploy brings forward.
func (s *Service) ensureNamespace(ctx context.Context, a App) error {
	if err := s.orch.EnsureNamespace(ctx, orchestrator.NamespaceSpec{
		Owner:   orchestrator.OwnerID(a.OwnerID),
		Name:    a.Namespace,
		Project: s.networkProject(ctx, s.q, a),
	}); err != nil {
		return err
	}
	s.forgetPrivateNetwork(a.Namespace)
	return nil
}

// asReleased is the app as a release will run it: with the release's port,
// visibility and source rather than whatever the app row says now, which a
// saved change not yet deployed may have moved.
func asReleased(a App, release Release) App {
	a.Port = release.Port
	a.Internal = release.Internal
	a.Source = release.Source
	// Nothing routes to a workload on a schedule, so it holds no hostname:
	// between runs there is nothing behind it to answer.
	if release.CronSchedule != "" {
		a.Port = 0
	}
	return a
}

// wakerFor is where a sleeping or waking app's hostnames are routed: the
// waker, where the install has one and the app has hostnames to route. The
// same sink as every other apply, so the reconciler restoring a drifted
// workload restores a sleeping one asleep.
func (s *Service) wakerFor(a App, hosts []string) *orchestrator.WakerEndpoint {
	if !a.Sleep.Asleep() || s.opts.Waker == nil || len(hosts) == 0 {
		return nil
	}
	return s.opts.Waker
}

// tlsHosts narrows a set of hostnames to those the install's certificate covers.
//
// The certificate is the ingress controller's default, which an operator
// configures as a wildcard for the platform domain. Nothing here can inspect it,
// so coverage is inferred from the one thing that is knowable: a *.<app domain>
// wildcard matches exactly one label under that domain.
//
// A custom domain therefore never qualifies, and cannot — the reserved-name rule
// refuses any claim under the platform domain. Saying so here rather than
// listing every host is what stops the platform serving a certificate a browser
// will reject.
func (s *Service) tlsHosts(hosts []string) []string {
	if !s.opts.WildcardTLS {
		return nil
	}
	return domain.WildcardHosts(hosts, s.opts.AppDomain)
}

// issuedHosts narrows a set of hostnames to those that get a certificate of
// their own: every one the platform wildcard cannot cover, which is to say every
// custom domain, and only when the install has an issuer to ask.
//
// Decided by coverage rather than by whether wildcard TLS is on. A platform
// hostname with wildcard TLS off stays on plain HTTP as before — issuing it a
// certificate of its own would spend the issuer's rate limit on names an
// operator chose to serve without one.
func (s *Service) issuedHosts(hosts []string) []string {
	if s.opts.CertIssuer == "" {
		return nil
	}
	var out []string
	for _, h := range hosts {
		if !domain.CoveredByPlatformWildcard(h, s.opts.AppDomain) {
			out = append(out, h)
		}
	}
	return out
}

// cnameTarget reads the install's ExternalDNS target.
//
// Read on each apply rather than captured at startup, so changing it in
// settings takes effect on the next deploy instead of at the next restart —
// a setting that needs the process bounced is one people assume is broken.
func (s *Service) cnameTarget(ctx context.Context) string {
	row, err := s.q.GetPlatformDNS(ctx)
	if err != nil {
		// No settings yet is the normal starting state, and an unreachable
		// database has already failed louder elsewhere. Either way the honest
		// answer is no annotation.
		return ""
	}
	return row.CnameTarget
}

// cnameTargetFor returns the ExternalDNS target for an app, or empty.
//
// Empty for an app that has switched the behaviour off, and empty when the
// install has no target — an annotation pointing at nothing would be worse
// than none, because ExternalDNS would publish a CNAME to an empty name rather
// than fall back to what it does by default.
func cnameTargetFor(a App, target string) string {
	if !a.CNAMEOnly || target == "" {
		return ""
	}
	return target
}

// managedInput describes where the app's platform hostname, if it holds one,
// belongs under the current app domain.
//
// Read on every apply, where the reservations matter only if the hostname is
// moving. A failed read of the install's stored addresses falls back to the
// configured ones, logged: an apply refused because the registry setting
// could not be read would take the app down over a name it is not changing.
func (s *Service) managedInput(ctx context.Context, a App) domain.ManagedInput {
	reserved, err := s.CustomDomainReservations(ctx)
	if err != nil {
		s.log.Warn("could not read every address the install is reached at; "+
			"checking the app's hostname against the configured ones",
			slog.String("app", a.Name), slog.String("error", err.Error()))
		reserved = s.configuredReservations()
	}
	return domain.ManagedInput{
		OwnerID: a.OwnerID, AppID: a.ID, AppName: a.Name,
		AppDomain: s.opts.AppDomain, TLS: s.opts.WildcardTLS,
		Reserved: reserved,
	}
}

// servesHTTP reports whether an app can take traffic through a hostname: it
// has a port, and it is not internal. A workload with no port takes no
// traffic, and an internal one speaks a protocol an HTTP hostname cannot
// carry — a database, behind a Service on its own port rather than the one
// the ingress controller sends to.
func servesHTTP(a App) bool { return a.Port > 0 && !a.Internal }

// reconcileHosts brings the app's platform hostname in line with the app
// domain and returns every hostname that should be routed to it.
//
// None at all for an app that cannot serve HTTP, its platform hostname and
// custom domains alike, but nothing is released: the names stay the app's, and
// giving it a port again, or making it public again, routes them as they were.
// Releasing them instead would hand an app's address to whoever asked next
// while its owner was changing a setting.
func (s *Service) reconcileHosts(
	ctx context.Context, q *dbgen.Queries, a App,
) ([]string, error) {
	if _, err := domain.ReconcileManaged(ctx, q, s.managedInput(ctx, a)); err != nil {
		return nil, fmt.Errorf("app: reconcile hostname: %w", err)
	}
	return routedHosts(ctx, q, a)
}

// routedHosts is every hostname routed to an app, read without reconciling
// anything: none for an app that cannot serve HTTP.
func routedHosts(ctx context.Context, q *dbgen.Queries, a App) ([]string, error) {
	if !servesHTTP(a) {
		return nil, nil
	}
	// Routable rather than every row: a custom domain that has not been proven
	// is a claim, and routing one would let somebody take traffic for a name
	// they do not control.
	hosts, err := domain.RoutableHosts(ctx, q, a.ID)
	if err != nil {
		return nil, fmt.Errorf("app: read hostnames: %w", err)
	}
	return hosts, nil
}

// List returns an owner's apps with live status attached.
//
// Carries how the last deployment ended as well as how the workload is doing.
// They are different questions and only one of them was being asked: a failed
// deploy leaves the previous workload running, so the app stays green while the
// change somebody made never took.
func (s *Service) List(ctx context.Context, ownerID string) ([]App, error) {
	rows, err := s.q.ListAppsWithLastDeploy(ctx, ownerID)
	if err != nil {
		return nil, fmt.Errorf("app: list: %w", err)
	}

	out := make([]App, 0, len(rows))
	for _, row := range rows {
		a := toApp(row.App)
		a.LastDeploy = row.LastDeployStatus
		out = append(out, a)
	}
	s.attachListed(ctx, out, true)
	return out, nil
}

// attachListed gives a list's apps what Get gives one: live status, the
// hostname, variables and volumes, and the baseline when asked for.
//
// The cluster is asked once for the lot, not once per app, and while the
// database is being read: a project of fifteen services was fifteen GETs one
// after another, each waiting on the client's rate limit, and the page with
// them. Nothing is cached; every status is read for this call.
func (s *Service) attachListed(ctx context.Context, apps []App, baseline bool) {
	var (
		statuses map[orchestrator.Ref]orchestrator.AppStatus
		wg       sync.WaitGroup
	)
	// What the cluster is asked about is read before the database pass
	// starts writing to the apps, and the answer applied once both are done:
	// neither side may read an App the other is writing.
	refs := make([]orchestrator.Ref, len(apps))
	names := make([]string, len(apps))
	for i := range apps {
		refs[i], names[i] = apps[i].Ref(), apps[i].Name
	}
	wg.Go(func() {
		_ = s.guard.Once("read services' status", func() { statuses = s.listStatuses(ctx, refs, names) })
	})
	for i := range apps {
		s.attachHost(ctx, &apps[i])
		if baseline {
			s.attachBaseline(ctx, &apps[i])
		}
	}
	wg.Wait()
	for i := range apps {
		if status, ok := statuses[refs[i]]; ok {
			apps[i].Status = status
			apps[i].StatusKnown = true
		}
	}
}

// listStatuses reads the live status of every app it is given that has a
// workload, tolerating an unreachable cluster as statusOf does.
func (s *Service) listStatuses(
	ctx context.Context, refs []orchestrator.Ref, names []string,
) map[orchestrator.Ref]orchestrator.AppStatus {
	if len(refs) == 0 {
		return nil
	}
	if lister, ok := s.orch.(orchestrator.StatusLister); ok {
		statuses, err := lister.AppStatuses(ctx, refs)
		if err != nil {
			s.log.Debug("statuses unavailable", slog.String("error", err.Error()))
		}
		return statuses
	}
	// One at a time for an orchestrator that cannot list them.
	out := make(map[orchestrator.Ref]orchestrator.AppStatus, len(refs))
	for i, ref := range refs {
		if status, ok := s.statusOf(ctx, ref, names[i]); ok {
			out[ref] = status
		}
	}
	return out
}

// Count returns how many apps an owner has.
func (s *Service) Count(ctx context.Context, ownerID string) (int64, error) {
	n, err := s.q.CountApps(ctx, ownerID)
	if err != nil {
		return 0, fmt.Errorf("app: count: %w", err)
	}
	return n, nil
}

// Get returns one app by name, with live status.
func (s *Service) Get(ctx context.Context, ownerID, name string) (App, error) {
	row, err := s.q.GetApp(ctx, dbgen.GetAppParams{OwnerID: ownerID, Name: name})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return App{}, ErrNotFound
		}
		return App{}, fmt.Errorf("app: get: %w", err)
	}
	a := toApp(row)
	// The cluster read alongside the database's, as attachListed does.
	var (
		status orchestrator.AppStatus
		known  bool
		wg     sync.WaitGroup
	)
	ref, name := a.Ref(), a.Name
	wg.Go(func() {
		_ = s.guard.Once("read a service's status", func() { status, known = s.statusOf(ctx, ref, name) })
	})
	s.attachHost(ctx, &a)
	s.attachBaseline(ctx, &a)
	wg.Wait()
	a.Status, a.StatusKnown = status, known
	return a, nil
}

func (s *Service) attachBaseline(ctx context.Context, a *App) {
	if a.ActiveReleaseID != nil {
		a.BaselineState = BaselineReady
		return
	}
	if a.Image == PendingImage {
		a.BaselineState = BaselinePendingImage
		return
	}
	row, err := s.q.GetReleaseBackfillState(ctx, dbgen.GetReleaseBackfillStateParams{
		OwnerID: a.OwnerID, AppID: a.ID,
	})
	if err == nil {
		a.BaselineState = row.State
		a.BaselineError = row.LastError
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		s.log.Debug("baseline status unavailable",
			slog.String("app", a.Name), slog.String("error", err.Error()))
	}
	if a.BaselineState == "" {
		a.BaselineState = BaselinePending
	}
}

// attachHost reads the app's hostname, tolerating a store that will not answer.
//
// The platform hostname only, and only while it is routed. Taking the first of
// every domain the app holds, as this used to, was right while every app had a
// platform hostname to come first; an app that has none would now be shown at
// a custom domain that may not even be proven yet.
// attachLastDeploy reads how an app's latest deployment went, and which it
// was. Without one the fields stay empty, as they are for an app that has
// never deployed.
func (s *Service) attachLastDeploy(ctx context.Context, a *App) {
	row, err := s.q.LastDeployOfApp(ctx, dbgen.LastDeployOfAppParams{OwnerID: a.OwnerID, AppID: a.ID})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			s.log.Debug("last deploy unavailable",
				slog.String("app", a.Name), slog.String("error", err.Error()))
		}
		return
	}
	a.LastDeploy, a.LastDeployID = row.Status, row.ID
}

func (s *Service) attachHost(ctx context.Context, a *App) {
	if held, ok, err := domain.GetManaged(ctx, s.q, a.ID); err != nil {
		s.log.Debug("hostname unavailable",
			slog.String("app", a.Name), slog.String("error", err.Error()))
	} else if ok && servesHTTP(*a) && s.opts.AppDomain != "" {
		a.Host = held.Host
		a.TLS = s.opts.WildcardTLS && domain.CoveredByPlatformWildcard(held.Host, s.opts.AppDomain)
	}
	// Gated as reconcileHosts gates routing — an app with no HTTP port is
	// routed none of its names — but not on the app domain, which a custom
	// domain is routed without.
	if servesHTTP(*a) {
		host, err := s.q.GetPrimaryCustomDomain(ctx, a.ID)
		switch {
		case err == nil:
			a.CustomHost = host
		case !errors.Is(err, pgx.ErrNoRows):
			s.log.Debug("custom domain unavailable",
				slog.String("app", a.Name), slog.String("error", err.Error()))
		}
	}

	// Read on the same pass. Storage changes what the app page can offer —
	// scaling, and whether a deploy will recreate — so a caller holding an App
	// without it would be deciding from a partial picture.
	// As they will deploy, staged edits included: a page lists what
	// somebody typed, marked with whether it is deployed yet.
	if vars, err := s.desiredVariablesFor(ctx, s.q, a.OwnerID, a.ID); err == nil {
		a.Variables = vars
	}
	if vols, err := s.volumesFor(ctx, s.q, a.ID); err == nil {
		a.Volumes = vols
	} else {
		s.log.Debug("volumes unavailable",
			slog.String("app", a.Name), slog.String("error", err.Error()))
	}
}

// statusOf reads one app's live state, tolerating an unreachable cluster:
// known is false when there is none to show.
//
// A cluster that cannot be reached must not turn a list page into an error
// page: the records are still real and the operator still needs to see them.
func (s *Service) statusOf(ctx context.Context, ref orchestrator.Ref, name string) (orchestrator.AppStatus, bool) {
	status, err := s.orch.AppStatus(ctx, ref)
	if err != nil {
		if !errors.Is(err, orchestrator.ErrNotFound) {
			s.log.Debug("status unavailable",
				slog.String("app", name), slog.String("error", err.Error()))
		}
		return orchestrator.AppStatus{}, false
	}
	return status, true
}

// Deployments returns an app's deployment history, newest first.
func (s *Service) Deployments(
	ctx context.Context, ownerID string, appID uuid.UUID, limit int32,
) ([]Deployment, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.q.ListDeployments(ctx, dbgen.ListDeploymentsParams{
		OwnerID: ownerID, AppID: appID, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("app: list deployments: %w", err)
	}
	appRow, err := s.q.GetAppByID(ctx, dbgen.GetAppByIDParams{
		OwnerID: ownerID, ID: appID,
	})
	if err != nil {
		return nil, fmt.Errorf("app: read active release for deployments: %w", err)
	}

	out := make([]Deployment, 0, len(rows))
	for _, row := range rows {
		d := toDeployment(row)
		d.IsActive = sameRelease(d.ReleaseID, appRow.ActiveReleaseID)
		out = append(out, d)
	}
	return out, nil
}

// Activity is a deployment with enough context to render outside an app page.
type Activity struct {
	Deployment
	AppName      string
	AppNamespace string
}

// RecentActivity returns an owner's most recent deployments across every app.
func (s *Service) RecentActivity(
	ctx context.Context, ownerID string, limit int32,
) ([]Activity, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.q.ListRecentDeployments(ctx, dbgen.ListRecentDeploymentsParams{
		OwnerID: ownerID, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("app: recent activity: %w", err)
	}

	out := make([]Activity, 0, len(rows))
	for _, row := range rows {
		var releaseID *uuid.UUID
		if row.ReleaseID.Valid {
			id := uuid.UUID(row.ReleaseID.Bytes)
			releaseID = &id
		}
		a := Activity{
			Deployment: Deployment{
				ID: row.ID, AppID: row.AppID, ReleaseID: releaseID,
				Image: row.Image, Revision: row.Revision, Trigger: row.Trigger,
				ActorKind: row.ActorKind, ActorID: row.ActorID,
				Status: row.Status, Message: row.Message, StartedAt: row.StartedAt,
			},
			AppName:      row.AppName,
			AppNamespace: row.AppNamespace,
		}
		a.IsActive = sameRelease(a.ReleaseID, row.ActiveReleaseID)
		if row.FinishedAt.Valid {
			finished := row.FinishedAt.Time
			a.FinishedAt = &finished
		}
		out = append(out, a)
	}
	return out, nil
}

func sameRelease(releaseID *uuid.UUID, active pgtype.UUID) bool {
	return releaseID != nil && active.Valid && *releaseID == uuid.UUID(active.Bytes)
}

func toDeployment(row dbgen.Deployment) Deployment {
	d := Deployment{
		ID: row.ID, AppID: row.AppID, Image: row.Image,
		Revision: row.Revision, Trigger: row.Trigger,
		ActorKind: row.ActorKind, ActorID: row.ActorID,
		Status: row.Status, Message: row.Message, StartedAt: row.StartedAt,
	}
	if row.ReleaseID.Valid {
		id := uuid.UUID(row.ReleaseID.Bytes)
		d.ReleaseID = &id
	}
	if row.FinishedAt.Valid {
		finished := row.FinishedAt.Time
		d.FinishedAt = &finished
	}
	return d
}

// Deployment statuses. Active and superseded remain readable for legacy rows;
// new attempts finish as succeeded or failed. Which release is serving comes
// only from apps.active_release_id.
const (
	DeployRunning    = "running"
	DeployActive     = "active"
	DeploySucceeded  = "succeeded"
	DeployFailed     = "failed"
	DeploySuperseded = "superseded"
	// DeploySkipped is a push that changed none of the app's watch paths:
	// recorded so the history says why it did not deploy, and never run.
	DeploySkipped = "skipped"
)

// beginDeployment opens a new attempt without rewriting earlier history.
//
// Returns the new row's id, or uuid.Nil when history could not be written.
// History is useful, not load-bearing: failing a deploy because its audit row
// would not write is the wrong trade, and every caller checks for Nil rather
// than assuming.
func (s *Service) beginDeployment(
	ctx context.Context, ownerID string, a App, revision string, releaseIDs ...uuid.UUID,
) uuid.UUID {
	releaseID := uuid.Nil
	if len(releaseIDs) > 0 {
		releaseID = releaseIDs[0]
	}
	row, err := s.q.CreateDeployment(ctx, dbgen.CreateDeploymentParams{
		OwnerID: ownerID, AppID: a.ID, Image: a.Image,
		Revision: revision, Status: DeployRunning,
		ReleaseID: pgUUID(releaseID), Trigger: revision,
		ActorKind: "user",
	})
	if err != nil {
		s.log.Warn("could not record deployment",
			slog.String("app", a.Name), slog.String("error", err.Error()))
		return uuid.Nil
	}
	return row.ID
}

// endDeployment says how it went.
//
// Without this every row stays "running" for ever, and a history of finished
// deployments reads as a list of things still in progress — which is what this
// shipped as, because FinishDeployment existed and nothing called it.
func (s *Service) endDeployment(
	ctx context.Context, ownerID string, appID, releaseID, id uuid.UUID, cause error,
) error {
	// The pointer is authoritative now. If cluster apply worked but activation
	// did not, surface the mismatch and record a failed attempt rather than
	// returning success while reads continue to name the prior release.
	if cause == nil && releaseID != uuid.Nil {
		if n, err := s.q.SetActiveRelease(ctx, dbgen.SetActiveReleaseParams{
			OwnerID: ownerID, AppID: appID, ReleaseID: pgUUID(releaseID),
		}); err != nil || n != 1 {
			if err == nil {
				err = fmt.Errorf("updated %d rows", n)
			}
			cause = fmt.Errorf("app: activate release: %w", err)
			s.log.Warn("could not activate release",
				slog.String("app_id", appID.String()),
				slog.String("release_id", releaseID.String()),
				slog.String("error", err.Error()))
		}
	}

	status, message := DeploySucceeded, ""
	if cause != nil {
		status, message = DeployFailed, cause.Error()
	}
	if id != uuid.Nil {
		if _, err := s.q.FinishDeployment(ctx, dbgen.FinishDeploymentParams{
			OwnerID: ownerID, ID: id, Status: status, Message: message,
		}); err != nil {
			s.log.Warn("could not finish deployment record",
				slog.String("error", err.Error()))
		}
	}
	return cause
}

// deployCurrentRelease resolves and snapshots desired release-owned state
// before the orchestrator is called. A resolution failure therefore leaves the
// previous workload and active-release pointer untouched.
func (s *Service) deployCurrentRelease(
	ctx context.Context, ownerID string, a App, trigger string,
) error {
	// Before the release is written: a refused deploy leaves no release
	// behind it. A caller that asked already has its context say so.
	ctx, err := s.askAdmission(ctx, admitRequest(a, admitTriggerFor(trigger, "user")))
	if err != nil {
		return err
	}
	release, err := s.createRelease(ctx, s.q, a, "")
	if err != nil {
		return err
	}
	return s.deployReleaseOperation(ctx, ownerID, a, release, trigger)
}

func (s *Service) deployReleaseOperation(
	ctx context.Context, ownerID string, a App, release Release, trigger string,
) error {
	_, err := s.admitDeployment(ctx, ownerID, a, trigger, release.ID, false)
	return err
}

// Scale changes the replica count and reapplies.
//
// Never staged, even with StageChanges on. Scaling is also how the platform
// stops a team's apps and starts them again — a wrapper's billing does — and
// a stop that waited for somebody to press Deploy would not be one.
func (s *Service) Scale(ctx context.Context, ownerID, name string, replicas int32) (App, error) {
	if replicas < 0 || replicas > 50 {
		return App{}, errors.New("replicas must be between 0 and 50")
	}

	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return App{}, err
	}
	if !a.Source.Workload() {
		return App{}, ErrNoWorkload
	}

	// Storage is the reason, not replicas: a volume mounts on one node at a
	// time, so the second pod has nowhere to go. Said here rather than left to
	// the orchestrator, because this is where somebody asked for it.
	if replicas > 1 && len(a.Volumes) > 0 {
		return App{}, fmt.Errorf(
			"app: %s has storage attached, so it runs one replica — "+
				"detach its volumes to scale it", name)
	}

	// A scale rolls out like any deploy, and is asked about before the count
	// is written — before the transaction below, so a slow hook holds up only
	// this scale. Not a scale to zero: that stops the app, which nothing
	// should be able to refuse — it is how a wrapper stops one — and not a
	// count it already runs, which changes nothing.
	asked := true
	switch {
	case replicas == 0:
		ctx = markAdmitted(ctx, ownerID, a.Name)
	case replicas != a.Replicas:
		req := admitRequest(a, AdmitScale)
		req.Replicas = replicas
		if ctx, err = s.askAdmission(ctx, req); err != nil {
			return App{}, err
		}
	default:
		asked = false
	}

	// The quota check, the count, the release and the deploy's admission
	// share a transaction: two scales racing each other cannot both fit in
	// the room for one, and a scale whose deploy is refused — one already in
	// flight, say — leaves the count as it was rather than saying the app runs
	// what it does not.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return App{}, fmt.Errorf("app: begin scale: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op once committed
	q := s.q.WithTx(tx)

	if err := s.admit(ctx, q, ownerID, quotaChange{
		Changed: a.ID, Reshape: func(sh shape) shape { sh.Replicas = replicas; return sh },
	}); err != nil {
		return App{}, err
	}
	row, err := q.SetAppReplicas(ctx, dbgen.SetAppReplicasParams{
		OwnerID: ownerID, ID: a.ID, Replicas: replicas,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return a, nil
		}
		return App{}, fmt.Errorf("app: scale: %w", err)
	}
	if !asked {
		// The count was changed by somebody else after it was read, so this
		// is a scale after all: start again, to ask about it before any
		// transaction rather than have the fallback ask inside this one.
		if err := tx.Rollback(ctx); err != nil {
			return App{}, fmt.Errorf("app: abandon scale: %w", err)
		}
		return s.Scale(ctx, ownerID, name, replicas)
	}
	updated := toApp(row)
	if err := s.admitScaledTx(ctx, q, ownerID, updated, fmt.Sprintf("scale:%d", replicas)); err != nil {
		return App{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return App{}, fmt.Errorf("app: commit scale: %w", err)
	}
	return updated, nil
}

// admitScaledTx admits the rollout of a new replica count, and nothing else,
// on Scale's transaction: the release the app runs, again, with the count
// changed. Not a release made from the app as it is now, as every other
// deploy is — that would carry whatever is staged, a scale would deploy
// changes nobody asked to deploy, and a scale is the one deploy a wrapper
// may let a team make whatever else it holds (a stop is not even asked
// about). What is staged stays staged.
//
// An app that has never run has no release to scale: the count is saved, and
// its first deploy runs it.
func (s *Service) admitScaledTx(ctx context.Context, q *dbgen.Queries, ownerID string, a App, trigger string) error {
	if a.ActiveReleaseID == nil {
		return nil
	}
	row, err := q.GetAppRelease(ctx, dbgen.GetAppReleaseParams{
		OwnerID: ownerID, AppID: a.ID, ID: *a.ActiveReleaseID,
	})
	if err != nil {
		return fmt.Errorf("app: read the release to scale: %w", err)
	}
	release, err := s.rescaleRelease(ctx, q, toRelease(row), a.Replicas, a.ConfigVersion)
	if err != nil {
		return err
	}
	_, err = s.admitDeploymentTx(ctx, q, ownerID, a, trigger, release.ID, false, "user")
	return err
}

// Redeploy reapplies the current spec, which restarts the workload's pods.
func (s *Service) Redeploy(ctx context.Context, ownerID, name string) error {
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return err
	}
	if !a.Source.Workload() {
		return ErrNoWorkload
	}
	if ctx, err = s.askAdmission(ctx, admitRequest(a, AdmitRedeploy)); err != nil {
		return err
	}
	// Both source kinds stop at durable admission. The process worker claims
	// the row independently, so disconnecting this request cannot cancel the
	// build or rollout it admitted.
	// A service built only from uploads has no repository to build again:
	// it rolls out what its last upload built, as an image app would.
	if a.Source == SourceGit && (a.Repo.Set() || a.Image == PendingImage) {
		_, err := s.admitDeployment(ctx, ownerID, a, "redeploy", uuid.Nil, true)
		return err
	}

	return s.deployCurrentRelease(ctx, ownerID, a, "redeploy")
}

// buildIfNeeded turns a repository into an image before the app is applied.
//
// Returns the app with the image the build produced. Nothing is applied when a
// build fails: the alternative is redeploying the previous image under a
// deployment that says it built the current commit, which is a lie the
// deployments list would then tell for as long as it is kept.
//
// An image-sourced app passes straight through — there is nothing to build,
// which is also why the Build logs tab says so for those.
func (s *Service) buildIfNeeded(
	ctx context.Context, ownerID string, a App, deployID uuid.UUID,
) (App, error) {
	if a.Source != SourceGit {
		return a, nil
	}

	image, err := s.runBuild(ctx, ownerID, a, deployID, revisionFor(deployID))
	if err != nil {
		return a, err
	}

	// Stored before the apply. If the apply fails, the image is still the one
	// that was built, and retrying deploys it rather than building it again.
	if _, err := s.q.SetAppImage(ctx, dbgen.SetAppImageParams{
		OwnerID: ownerID, ID: a.ID, Image: image,
	}); err != nil {
		return a, fmt.Errorf("app: record built image: %w", err)
	}
	a.Image = image

	// Re-read rather than patched by hand: the build wrote the image and,
	// when it could work it out, the uid the image runs as. Applying the
	// caller's stale copy would deploy the new image with the old answer to
	// "who does this run as", which is the difference between starting and
	// CreateContainerConfigError.
	if fresh, err := s.Get(ctx, ownerID, a.Name); err == nil {
		return fresh, nil
	}
	return a, nil
}

// revisionFor is the tag a build pushes to.
//
// Derived from the deployment id, so the tag names the deploy that produced it
// and two deploys of the same commit do not overwrite each other's image —
// which matters because rolling back means pulling the older one.
func revisionFor(deployID uuid.UUID) string {
	return "d" + strings.ReplaceAll(deployID.String(), "-", "")[:16]
}

// Delete removes the workload from the cluster and then the record.
//
// Cluster first: if the record went first and the cluster call failed, the
// workload would keep running with nothing left to describe it.
func (s *Service) Delete(ctx context.Context, ownerID, name string) error {
	row, err := s.q.GetApp(ctx, dbgen.GetAppParams{OwnerID: ownerID, Name: name})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("app: read delete target: %w", err)
	}
	a := toApp(row)
	var serving uuid.UUID
	if err := s.withAppConvergenceLock(ctx, a.ID, func() error {
		current, err := s.q.GetAppByID(ctx, dbgen.GetAppByIDParams{
			OwnerID: ownerID, ID: a.ID,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("app: re-read delete target: %w", err)
		}
		a = toApp(current)
		if _, err := s.liveOperation(ctx, a); err == nil {
			return ErrOperationInFlight
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		serving = s.servingDeployment(ctx, a)
		// A bucket's files go before its row: once the row is gone nothing
		// knows the bucket is there to be emptied, and it would be kept, and
		// counted, for nobody.
		if !a.Source.Workload() {
			if err := s.deleteBucket(ctx, a); err != nil {
				return err
			}
		}
		if err := s.orch.DeleteApp(ctx, a.Ref()); err != nil {
			return err
		}
		if err := s.orch.DeleteNamespace(ctx, a.Namespace); err != nil {
			return err
		}
		if err := s.q.DeleteApp(ctx, dbgen.DeleteAppParams{
			OwnerID: ownerID, ID: a.ID,
		}); err != nil {
			return fmt.Errorf("app: delete: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	s.log.Info("app deleted",
		slog.String("owner", ownerID), slog.String("name", name))
	s.notifyRoutes(RouteChange{Kind: RouteChangeApp, OwnerID: ownerID, AppID: a.ID, App: a.Name})
	// Its deployments went with it, so the one that was serving is removed
	// in Railway's sense. Read before the rows went, as servingDeployment.
	s.emit(ctx, Event{
		Kind: EventDeployRemoved, OwnerID: ownerID, ProjectID: a.ProjectID,
		AppID: a.ID, AppName: a.Name, DeploymentID: serving,
	})
	return nil
}

// Namespace derives a workload's namespace from its owner and name.
//
// A fixed-width hash rather than a slug of the name. Slugging then truncating
// to fit Kubernetes' 63-character limit is how two differently-named apps end
// up sharing a namespace and deleting each other — the truncation silently
// removes the part that made them unique. A hash has no such failure mode, and
// the readable name lives in a label instead.
func Namespace(ownerID, name string) string {
	sum := sha256.Sum256([]byte(ownerID + "/" + name))
	return "yacht-" + hex.EncodeToString(sum[:])[:16]
}

func toApp(row dbgen.App) App {
	a := App{
		ID:            row.ID,
		EnvSlug:       row.Environment,
		Service:       row.Service,
		OwnerID:       row.OwnerID,
		Name:          row.Name,
		Namespace:     row.Namespace,
		Image:         row.Image,
		Replicas:      row.Replicas,
		Port:          row.Port,
		Source:        Source(row.Source),
		RunAsUser:     row.RunAsUser,
		ConfigVersion: row.ConfigVersion,
		Repo: Repo{
			URL: row.RepoUrl, Branch: row.RepoBranch, Subdir: row.RepoSubdir,
		},
		GitHubPaused:         row.GithubPaused,
		Internal:             row.Internal,
		HealthPath:           row.HealthPath,
		Liveness:             row.HealthLiveness,
		StartCommand:         row.StartCommand,
		PreDeployCommand:     row.PreDeployCommand,
		CronSchedule:         row.CronSchedule,
		RestartPolicy:        orchestrator.RestartPolicy(row.RestartPolicy),
		RestartMaxRetries:    row.RestartMaxRetries,
		HealthTimeoutSeconds: row.HealthTimeoutSeconds,
		DockerfilePath:       row.DockerfilePath,
		WatchPaths:           row.WatchPaths,
		CPURequest:           row.CpuRequest,
		CPULimit:             row.CpuLimit,
		MemoryRequest:        row.MemoryRequest,
		MemoryLimit:          row.MemoryLimit,
		CreatedAt:            row.CreatedAt,
		UpdatedAt:            row.UpdatedAt,
		HTTPSOnly:            row.HttpsOnly,
		CNAMEOnly:            row.CnameOnly,
		ProjectID:            row.ProjectID.Bytes,
		X:                    row.CanvasX,
		Y:                    row.CanvasY,
		Sleep:                toSleep(row),
	}
	if row.Region != nil {
		a.Region = *row.Region
	}
	if row.GithubInstallationID != nil && row.GithubRepoID != nil {
		a.Repo.GitHub = GitHubRef{
			InstallationID: *row.GithubInstallationID, RepoID: *row.GithubRepoID,
		}
	}
	if row.ActiveReleaseID.Valid {
		id := uuid.UUID(row.ActiveReleaseID.Bytes)
		a.ActiveReleaseID = &id
	}
	return a
}

func marshalEnv(env map[string]string) ([]byte, error) {
	if env == nil {
		env = map[string]string{}
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("app: encode env: %w", err)
	}
	return b, nil
}

func unmarshalEnv(b []byte) map[string]string {
	out := map[string]string{}
	if len(b) > 0 {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

// isUniqueViolation reports whether err is a Postgres unique constraint
// violation (SQLSTATE 23505).
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "23505")
}

// SetHealth points a probe at a path, or removes it.
//
// Validated through AppSpec before anything is written: the same rules the
// cluster would apply, applied where somebody can read the reason.
func (s *Service) SetHealth(
	ctx context.Context, ownerID, name, healthPath string, liveness bool,
) error {
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return err
	}

	if !a.Source.Workload() {
		return ErrNoWorkload
	}

	probe := a
	probe.HealthPath = strings.TrimSpace(healthPath)
	probe.Liveness = liveness
	if err := (orchestrator.AppSpec{
		Ref: probe.Ref(), Image: probe.Image, Replicas: probe.Replicas,
		Port: probe.Port, HealthPath: probe.HealthPath, Liveness: probe.Liveness,
	}).Validate(); err != nil {
		return err
	}
	changed := probe.HealthPath != a.HealthPath || probe.Liveness != a.Liveness
	if changed && !s.opts.StageChanges {
		if ctx, err = s.askAdmission(ctx, admitRequest(probe, AdmitUpdate)); err != nil {
			return err
		}
	}

	row, err := s.q.SetAppHealth(ctx, dbgen.SetAppHealthParams{
		OwnerID: ownerID, ID: a.ID,
		HealthPath: probe.HealthPath, HealthLiveness: probe.Liveness,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("app: set health: %w", err)
	}

	updated := toApp(row)
	if s.opts.StageChanges {
		s.log.Info("health probe staged",
			slog.String("app", name), slog.String("path", probe.HealthPath),
			slog.Bool("liveness", probe.Liveness))
		return nil
	}
	if err := s.deployCurrentRelease(ctx, ownerID, updated, "health"); err != nil {
		return err
	}

	s.log.Info("health probe set",
		slog.String("app", name), slog.String("path", probe.HealthPath),
		slog.Bool("liveness", probe.Liveness))
	return nil
}

// runtimeOf returns what the app's source knows about running its image.
//
// Read from the source rather than stored on the app, so a correction to a
// blueprint reaches every app already deployed from it on their next apply.
func runtimeOf(a App) Blueprint {
	b, err := BlueprintFor(a.Source)
	if err != nil {
		b = Blueprint{}
	}
	// A built image's uid was discovered rather than declared, so it is not in
	// the blueprint — but it belongs in the same place, because every consumer
	// asks this one function what the app runs as.
	if a.RunAsUser > 0 {
		b.RunAsUser = a.RunAsUser
		if b.FSGroup == 0 {
			b.FSGroup = a.RunAsUser
		}
	}
	return b
}

// updatedBy is the app as Update will store it, in the fields RollsOut
// compares: what decides, before anything is written, whether the update is
// a deploy to ask about. It must read in as UpdateApp's parameters do.
func (a App) updatedBy(in UpdateInput, image string) App {
	next := a
	next.Image = image
	next.Port = in.Port
	next.Internal = in.Internal
	next.CPURequest, next.CPULimit = in.CPURequest, in.CPULimit
	next.MemoryRequest, next.MemoryLimit = in.MemoryRequest, in.MemoryLimit
	next.StartCommand = strings.TrimSpace(in.StartCommand)
	next.PreDeployCommand = strings.TrimSpace(in.PreDeployCommand)
	next.CronSchedule = strings.TrimSpace(in.CronSchedule)
	next.RestartPolicy = cmp.Or(in.RestartPolicy, orchestrator.RestartOnFailure)
	next.RestartMaxRetries = restartRetriesFor(in.RestartPolicy, in.RestartMaxRetries)
	next.HealthTimeoutSeconds = in.HealthTimeoutSeconds
	return next
}
