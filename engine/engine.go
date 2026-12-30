// Package engine composes Yacht for a program to run — this repository's own
// cmd/yacht, or an application wrapping the engine with its own identity,
// chrome, notifications and orchestrator.
//
// The engine's packages are internal, which is what keeps them free to change.
// This package is the one public surface: the four seams, as aliases of the
// internal types so a wrapping application can name and implement them, and
// the composition that cmd/yacht used to hold, so a wrapper runs the same
// engine the same way with overrides rather than a copy of main.
//
// A wrapping application does:
//
//	cfg, _ := engine.LoadConfig()
//	engine.Run(ctx, cfg, engine.Overrides{
//		Slots:    myChrome{},          // brand, header tools, banner, extra nav
//		Identity: myOrganisations,     // who a request acts as
//		Extra:    engine.ExtraRoutes{Owner: mountBilling},
//	})
//
// Everything the engine does — apps, deploys, builds, domains, certificates,
// storage, teams — is unchanged underneath.
package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/codeblocktz/yacht/internal/account"
	"github.com/codeblocktz/yacht/internal/apitoken"
	"github.com/codeblocktz/yacht/internal/app"
	"github.com/codeblocktz/yacht/internal/audit"
	"github.com/codeblocktz/yacht/internal/cluster"
	"github.com/codeblocktz/yacht/internal/config"
	"github.com/codeblocktz/yacht/internal/dbrelease"
	"github.com/codeblocktz/yacht/internal/disposable"
	"github.com/codeblocktz/yacht/internal/domain"
	"github.com/codeblocktz/yacht/internal/github"
	"github.com/codeblocktz/yacht/internal/guard"
	"github.com/codeblocktz/yacht/internal/identity"
	"github.com/codeblocktz/yacht/internal/mailstatus"
	"github.com/codeblocktz/yacht/internal/notify"
	"github.com/codeblocktz/yacht/internal/orchestrator"
	"github.com/codeblocktz/yacht/internal/orchestrator/k8s"
	"github.com/codeblocktz/yacht/internal/registry"
	"github.com/codeblocktz/yacht/internal/retire"
	"github.com/codeblocktz/yacht/internal/secret"
	"github.com/codeblocktz/yacht/internal/store"
	"github.com/codeblocktz/yacht/internal/turnstile"
	"github.com/codeblocktz/yacht/internal/web"
	"github.com/codeblocktz/yacht/internal/webhook"
)

// The seams, by their engine names. Aliases rather than copies: a value a
// wrapper builds against these is the same type the engine consumes.
type (
	// Config is the engine's configuration, read from YACHT_* variables.
	Config = config.Config

	// UsageMeter prices a project for its settings' Usage section, from a
	// UsageRequest — the project's apps, by id, and what each sent to the
	// internet this month where the install measures it — into a
	// ProjectUsage written in the wrapper's own money. UsageLine is one row.
	UsageMeter   = web.UsageMeter
	UsageRequest = web.UsageRequest
	UsageApp     = web.UsageApp
	ProjectUsage = web.ProjectUsage
	UsageLine    = web.UsageLine
	// UsageSummarizer is a UsageMeter that also totals the workspace's
	// month for /usage: a UsageSummary of what it used and what the plan
	// includes, the bill, a limit, the breakdown and the plan line, for the
	// month a WorkspaceUsageRequest asks.
	UsageSummarizer       = web.UsageSummarizer
	WorkspaceUsageRequest = web.WorkspaceUsageRequest
	UsageSummary          = web.UsageSummary
	UsageLimit            = web.UsageLimit
	UsageCharge           = web.UsageCharge
	UsageTotal            = web.UsageTotal
	UsagePlan             = web.UsagePlan

	// Owner is the principal a request acts as. The engine treats ID as
	// opaque; a wrapper may make it an organisation's.
	Owner = identity.Owner
	// IdentityProvider resolves a request to an Owner — seam 2.
	IdentityProvider = identity.Provider

	// Slots is the chrome around every page, as data — seam 3.
	Slots = web.Slots
	// SlotProvider fills the chrome for one request.
	SlotProvider = web.SlotProvider
	// SlotProviderFunc is a SlotProvider from a function.
	SlotProviderFunc = web.SlotProviderFunc
	// DefaultSlots is the engine's own chrome, to start from and adjust.
	DefaultSlots = web.DefaultSlots
	NavGroup     = web.NavGroup
	NavItem      = web.NavItem
	Crumb        = web.Crumb
	// SidebarProjects is the sidebar's project tree, which DefaultSlots fills
	// from the team's projects; SidebarProject and SidebarApp are its rows.
	// A wrapper that sets Slots.SidebarTop replaces the engine's team
	// switcher with its own; every NavItem it adds is also a page in the
	// command palette, with nothing to register.
	SidebarProjects = web.SidebarProjects
	SidebarProject  = web.SidebarProject
	SidebarApp      = web.SidebarApp
	// ExtraRoutes are routes a wrapper mounts inside the engine's role gates.
	ExtraRoutes = web.ExtraRoutes
	// Surfaces is which optional pages a request is offered, including
	// whether its person is an operator — what a wrapper's chrome reads to
	// decide whether to offer its own install-wide pages — and ActingAs, the
	// team an operator is acting as for support. The engine's layout draws
	// the acting notice above any Banner a wrapper sets, so it cannot be
	// hidden; a wrapper reads ActingAs to decide what else to show beside it.
	Surfaces = web.Surfaces

	// ActingCheck decides, on every request, whether a person may act as a
	// team other than their own. See OperatorCheck.
	ActingCheck = account.ActingCheck

	// Mailer delivers the engine's messages — seam 4.
	Mailer  = notify.Mailer
	Message = notify.Message
	// MailAction is a message's button: see Message.Action.
	MailAction = notify.Action
	// MailAttachment is a file a message carries: see Message.Attachments.
	MailAttachment = notify.Attachment

	// Orchestrator runs workloads — seam 1.
	Orchestrator = orchestrator.Orchestrator
	// NodeInfo is one machine, from Orchestrator.Nodes: its pool, its site —
	// where it is, empty on an install in one place — its region, and its
	// room.
	NodeInfo = orchestrator.NodeInfo
	// PreDeployer is what an Orchestrator also implements to run an app's
	// pre-deploy command, with the request and result that cross it. A
	// wrapper that supplies its own Orchestrator implements it to deploy apps
	// that have one; without it, their deploys fail with the reason.
	PreDeployer      = orchestrator.PreDeployer
	PreDeployRequest = orchestrator.PreDeployRequest
	PreDeployResult  = orchestrator.PreDeployResult

	// Role is a team role, for a wrapper gating pages of its own.
	Role = account.Role

	// User is a person with an account, as Server.Person reads the one
	// signed in.
	User = account.User

	// Turnstile checks a form was sent by a person: Cloudflare Turnstile,
	// which the engine's sign-in forms use with YACHT_TURNSTILE_SITE_KEY and
	// _SECRET, for a wrapper's own public forms. See NewTurnstile.
	Turnstile = turnstile.Verifier

	// AuditActor and AuditEvent are an entry in a team's audit log, for a
	// wrapper recording a change of its own there with Engine.Audit.Record.
	AuditActor = audit.Actor
	AuditEvent = audit.Event

	// Accounts is the engine's teams, people, invitations and sessions. A
	// wrapper's organisations build on it rather than beside it.
	Accounts = account.Service
	// Apps is the engine's app service: everything about workloads.
	Apps = app.Service

	// Quota is how much a team may commit — apps, CPU, memory, storage —
	// which Apps.SetQuota replaces. Named here so a wrapper can set one from
	// something of its own, a plan say, without the engine knowing what that
	// is. Zero in a field is unlimited.
	Quota = app.Quota
	// TeamUsage is a team's committed use beside its quota, and the pool
	// Apps.SetTeamPool placed its apps on, from Apps.TeamUsage and
	// Apps.TeamUsages.
	TeamUsage = app.TeamUsage

	// CapacitySnapshot is the whole install's room at one moment, from
	// Engine.Capacity: what the capacity policy sells of the machines, what
	// every team has committed, and what is still free to sell. CPU is in
	// millicores, memory and storage in bytes. It totals every team, so it is
	// for the install's operator and the wrapper's own arithmetic — a plan
	// catalogue saying how many more of each plan fit, say — and not for
	// showing to a customer beyond RoomShort.
	CapacitySnapshot = app.CapacitySnapshot
	// CapacityResource is one resource in a CapacitySnapshot.
	CapacityResource = app.CapacityResource
	// CapacityLevel is a snapshot's fullness in a word: ok, warn, full, or
	// unknown when the cluster could not be read.
	CapacityLevel = app.CapacityLevel
	// CapacityPolicy is how much of the install is sold, which the operator
	// edits on Admin → Capacity and Apps.SetCapacityPolicy replaces. Its
	// WakeReservePercent is the share of each sleeping app still counted as
	// committed, so that many of the sleepers can wake at once.
	CapacityPolicy = app.CapacityPolicy
	// SleepingCapacity is CapacitySnapshot.Sleeping: the apps asleep across
	// the install, their size awake, and the wake reserve held for them.
	SleepingCapacity = app.SleepingCapacity
	// BucketCapacity is CapacitySnapshot.Buckets, nil on an install with no
	// bucket store: the store's disk as Garage reports it, in bytes, less a
	// reserve kept free. Usable is what every team's buckets together may
	// fill — what a plan's bucket storage, times the teams sold it, is to be
	// checked against — and Free what they may still write. Past Usable the
	// store refuses every upload until there is room.
	BucketCapacity = app.BucketCapacity

	// SleepPolicy is whether apps sleep when idle and after how long: a
	// team's default, from Apps.TeamSleepDefault and Apps.SetTeamSleepDefault,
	// and what an app's own setting comes to beside it.
	SleepPolicy = app.SleepPolicy
	// SleepSetting is one app's own choice — its team's default, on, or off,
	// and an idle time of its own — which Apps.SetSleepSetting replaces.
	SleepSetting = app.SleepSetting
	SleepMode    = app.SleepMode
	// SleepStatus is everything about one app's sleeping, from
	// Apps.SleepStatus: its setting, its team's, what they come to, where it
	// stands, and its recent sleeps.
	SleepStatus = app.SleepStatus
	// Sleep is App.Sleep: an app's setting and state, read with the app.
	Sleep      = app.Sleep
	SleepState = app.SleepState
	// SleepInterval is one stretch an app spent asleep, from
	// Apps.SleepIntervals — what a meter subtracts; see AwakeWithin.
	SleepInterval = app.SleepInterval

	// Region is a place apps live in, as the operator describes it: what it
	// is called, its Edge, the StorageClass its volumes use, and whether new
	// apps may be placed in it. Apps.SetRegion replaces one.
	Region = app.Region
	// Edge is where a region's traffic enters: a hostname a custom domain
	// CNAMEs to, and the addresses behind it.
	Edge = app.Edge
	// RegionInfo is a region with what the cluster says is in it — its
	// machines, its sites, its apps — from Apps.Regions and Apps.Region. A
	// region the machines carry and nobody configured has Configured false.
	RegionInfo = app.RegionInfo
	// RegionChoice is what a form placing a new app offers, from
	// Apps.RegionChoice: whether there are regions at all, the open ones,
	// and the default.
	RegionChoice = app.RegionChoice
	// RegionCapacity is one region's room, in CapacitySnapshot.Regions.
	RegionCapacity = app.RegionCapacity

	// Route is one hostname the install answers — an app's issued address or
	// a domain a team brought — with the app's region and that region's
	// edge, from Engine.Routes. What a wrapper writing DNS reconciles from.
	Route = app.Route
	// RouteObserver is told, through Overrides.Routes, when an app's
	// hostnames or region change or a region's edge does. RouteChange says
	// which; RouteObserverFunc adapts a function.
	RouteObserver     = app.RouteObserver
	RouteObserverFunc = app.RouteObserverFunc
	RouteChange       = app.RouteChange
	RouteChangeKind   = app.RouteChangeKind

	// AdmitFunc is Overrides.Admit: asked before every deploy, it admits
	// with nil and refuses with an *AdmitRefusal, whose Message the person
	// or the Git host is shown. AdmitRequest is the deploy asked about, and
	// AdmitTrigger what is asking for it.
	AdmitFunc    = app.AdmitFunc
	AdmitRequest = app.AdmitRequest
	AdmitTrigger = app.AdmitTrigger
	AdmitRefusal = app.AdmitRefusal

	// Server is the engine's dashboard.
	Server = web.Server
	// Keeper seals secrets at rest.
	Keeper = secret.Keeper

	// Isolation is how far teams are kept apart on the cluster's network,
	// which Engine.SetNetworkIsolation changes while the engine runs.
	Isolation     = orchestrator.Isolation
	IsolationMode = orchestrator.IsolationMode
)

type (
	// Guard runs background work so a panic in it ends that work and not the
	// process; Panic is what it tells of one. See Engine.Guard.
	Guard = guard.Guard
	// Stuck is what a Guard tells of a loop that has gone quiet. See Alive.
	Stuck = guard.Stuck
	Panic = guard.Panic
)

// Alive is called by a loop a Guard runs, at the top of each pass, with how
// long until the next: a loop that stops calling it is reported as stuck.
func Alive(ctx context.Context, every time.Duration) { guard.Alive(ctx, every) }

// ErrPanicked is what work a Guard ran once failed with, when it panicked.
var ErrPanicked = guard.ErrPanicked

// ErrHeldBack is what Guard.Each returns for a record it did not run, because
// the last run panicked and its wait is not over: nothing was done for it.
var ErrHeldBack = guard.ErrHeldBack

const (
	RoleOwner  = account.RoleOwner
	RoleAdmin  = account.RoleAdmin
	RoleMember = account.RoleMember

	// AuditActorOperator is an audit entry made by the install's operator,
	// rather than by one of the team's people.
	AuditActorOperator = audit.ActorOperator

	// TurnstileOrigin, TurnstileScriptURL and TurnstileResponseField are
	// what a page drawing the widget needs: the origin its policy lets in,
	// the script, and the field the token arrives in.
	TurnstileOrigin        = turnstile.Origin
	TurnstileScriptURL     = turnstile.ScriptURL
	TurnstileResponseField = turnstile.ResponseField

	// SessionCookie is the cookie the engine's sessions live in.
	SessionCookie = web.SessionCookie

	// DefaultBrandName is the engine's own name, where its chrome puts it —
	// what a wrapper replaces.
	DefaultBrandName = web.DefaultBrandName

	// AdminNavHeading is the sidebar group of the operator's install-wide
	// pages. A wrapper mounting its own with ExtraRoutes.Operator appends
	// their entries to this group.
	AdminNavHeading = web.AdminNavHeading

	// The Admin console's groups, where a wrapper adds its operator pages
	// when Slots.Admin is set — its customers to AdminCustomersHeading, say —
	// and the workspace's settings group, where it adds its own when not.
	AdminCustomersHeading    = web.AdminCustomersHeading
	AdminClusterHeading      = web.AdminClusterHeading
	AdminInstallHeading      = web.AdminInstallHeading
	WorkspaceSettingsHeading = web.WorkspaceSettingsHeading

	// The levels a CapacitySnapshot can be at.
	CapacityOK      = app.CapacityOK
	CapacityWarn    = app.CapacityWarn
	CapacityFull    = app.CapacityFull
	CapacityUnknown = app.CapacityUnknown

	// What asks for a deploy, as AdmitRequest.Trigger says it.
	AdmitCreate      = app.AdmitCreate
	AdmitRedeploy    = app.AdmitRedeploy
	AdmitRollback    = app.AdmitRollback
	AdmitUpload      = app.AdmitUpload
	AdmitStaged      = app.AdmitStaged
	AdmitUpdate      = app.AdmitUpdate
	AdmitScale       = app.AdmitScale
	AdmitVolume      = app.AdmitVolume
	AdmitMove        = app.AdmitMove
	AdmitPush        = app.AdmitPush
	AdmitGitHubPush  = app.AdmitGitHubPush
	AdmitQueuedPush  = app.AdmitQueuedPush
	AdmitEnvironment = app.AdmitEnvironment
	AdmitPullRequest = app.AdmitPullRequest

	// AdmitTimeout is how long Admit has to answer.
	AdmitTimeout = app.AdmitTimeout

	// An app's sleep setting: its team's default, or on or off whatever that is.
	SleepInherit = app.SleepInherit
	SleepOn      = app.SleepOn
	SleepOff     = app.SleepOff

	// Where an app stands. Waking is its pods starting, with requests held.
	SleepAwake  = app.SleepAwake
	SleepAsleep = app.SleepAsleep
	SleepWaking = app.SleepWaking

	// RouteChangeApp is one app's hostnames or region; RouteChangeRegion a
	// region's edge.
	RouteChangeApp    = app.RouteChangeApp
	RouteChangeRegion = app.RouteChangeRegion

	// RegionLabel is the node label a region is read from:
	// topology.kubernetes.io/region.
	RegionLabel = orchestrator.RegionLabel

	// DefaultSleepAfter and MinSleepAfter bound the idle time: 30 minutes
	// where nobody says otherwise, and never under 5.
	DefaultSleepAfter = app.DefaultSleepAfter
	MinSleepAfter     = app.MinSleepAfter

	// The isolation modes; see the orchestrator's for what each lets through.
	IsolationTeam   = orchestrator.IsolationTeam
	IsolationStrict = orchestrator.IsolationStrict
	IsolationOff    = orchestrator.IsolationOff
)

var (
	// ImpersonateForm starts acting as a team, with the reason it is done —
	// for a wrapper's own customer pages. See web.ImpersonateForm.
	ImpersonateForm = web.ImpersonateForm

	// IsAdminPath reports whether a path is the Admin console's.
	IsAdminPath = web.IsAdminPath

	// ErrQuotaExceeded is what Apps refuses a change with when it would take
	// a team past its quota, for a wrapper that answers it with something of
	// its own rather than the engine's sentence.
	ErrQuotaExceeded = app.ErrQuotaExceeded

	// ErrAdmissionUnavailable is a deploy refused because Admit could not
	// decide: it failed, or took longer than AdmitTimeout. The cause is in
	// the log, never in what the person is shown.
	ErrAdmissionUnavailable = app.ErrAdmissionUnavailable

	// ErrCapacityFull is what Apps refuses a change with when the install
	// enforces its capacity policy and has no room left to sell for it. The
	// engine's sentence says how much more was needed and nothing about any
	// other team; a wrapper may answer it with its own, an upgrade prompt or
	// a waiting list, say.
	ErrCapacityFull = app.ErrCapacityFull

	// ErrSleepUnavailable is what putting an app to sleep is refused with on
	// an install with no waker (YACHT_WAKER_ADDR unset); ErrCannotSleep on an
	// app with no public hostname for a request to wake it through.
	ErrSleepUnavailable = app.ErrSleepUnavailable
	ErrCannotSleep      = app.ErrCannotSleep
	// ErrWakeNoRoom is a wake the install had no room for. The app stays
	// asleep, the refusal is recorded like any other capacity refusal, and a
	// request a minute later tries again.
	ErrWakeNoRoom = app.ErrWakeNoRoom

	// ErrMoveHasStorage is Apps.MoveApp refusing an app with a volume — every
	// database has one — whose data lives on its region's machines.
	ErrMoveHasStorage = app.ErrMoveHasStorage

	// ErrVolumeInUse is Apps.EraseVolume refusing a volume something still
	// mounts: stop the app first. ErrVolumeRetained is a cluster whose
	// storage keeps a volume's data when it is deleted, where erasing would
	// delete nothing.
	ErrVolumeInUse    = app.ErrVolumeInUse
	ErrVolumeRetained = app.ErrVolumeRetained
	// ErrVolumeReserved is "backups", the claim a database's backups are
	// kept on: no volume's name, to attach or to erase.
	ErrVolumeReserved = app.ErrVolumeReserved
	// ErrVolumeDeleting is a start refused because a volume's claim is still
	// being deleted — by EraseVolume, say. Try again once it is gone; a new,
	// empty one is made then.
	ErrVolumeDeleting = orchestrator.ErrVolumeDeleting
	// ErrRegionClosed is a region that cannot take a new app: closed, not
	// configured, or with no machine ready. ErrNoRegionOpen is an install
	// with regions where none can; ErrNoSuchRegion a name neither a machine
	// nor the regions table carries; ErrNoRegions asking for a region on an
	// install whose machines carry none.
	ErrRegionClosed = app.ErrRegionClosed
	ErrNoRegionOpen = app.ErrNoRegionOpen
	ErrNoSuchRegion = app.ErrNoSuchRegion
	ErrNoRegions    = app.ErrNoRegions

	// ValidateRegion is the rule a region name is held to — a Kubernetes
	// label value — for a wrapper reading regions from its own configuration.
	ValidateRegion = orchestrator.ValidateRegion

	// AwakeWithin is how long an app was awake in [from, to), given the
	// intervals Apps.SleepIntervals returned for that window.
	AwakeWithin = app.AwakeWithin

	// ValidatePool is the rule a pool name is held to — a Kubernetes label
	// value — by Apps.SetTeamPool, which places a team's apps on the nodes
	// joined to that pool, and by the add-node page that labels them. For a
	// wrapper that reads pool names from configuration of its own and would
	// rather refuse a bad one at start than on every placement.
	ValidatePool = orchestrator.ValidatePool

	// ContainerLimits is the most any one container of an app may ask for,
	// and what one that asks for nothing is given: the LimitRange in every
	// team's namespace, whatever the team's quota. For a wrapper describing
	// its plans by what the cluster will actually run.
	ContainerLimits = orchestrator.DefaultLimits

	// ParseIsolation reads a mode and a comma-separated list of CIDRs, as
	// YACHT_NETWORK_ISOLATION and YACHT_EGRESS_ALLOW give them.
	ParseIsolation = orchestrator.ParseIsolation

	// ErrNoNetworkIsolation is SetNetworkIsolation on an orchestrator that
	// enforces none: the in-memory one an install falls back to when the
	// cluster is unreachable, say.
	ErrNoNetworkIsolation = errors.New("this orchestrator enforces no network isolation")

	// NewTurnstile is a Turnstile for a site's keys, nil — checking
	// nothing — when either is empty. AllowTurnstile widens a response's
	// Content-Security-Policy to let the widget in, for the pages that draw
	// it; TurnstileMessage is what a person is told when it refused them.
	NewTurnstile     = turnstile.New
	AllowTurnstile   = turnstile.AllowWidget
	TurnstileMessage = turnstile.Message

	// DisposableEmail reports whether an address is at a domain handing out
	// throwaway mailboxes, or a subdomain of one: the embedded list open
	// sign-up refuses, for a wrapper's own forms.
	DisposableEmail = disposable.Address

	// LoadConfig reads the engine's configuration from the environment.
	LoadConfig = config.Load
	// Layout draws a page inside the engine's chrome.
	Layout = web.Layout
	// SurfacesFromContext reads them, in a SlotProvider or a handler behind
	// the engine's identity middleware.
	SurfacesFromContext = web.SurfacesFromContext
	// WithSurfaces sets them, for a wrapper's tests of its own chrome.
	WithSurfaces = web.WithSurfaces
	// WithOwner puts the resolved owner on a context, as the identity
	// provider does for each request: for a wrapper's tests.
	WithOwner = identity.NewContext
	// OwnerFromContext reads the Owner identity middleware resolved.
	OwnerFromContext = identity.FromContext
	// MustOwnerFromContext is OwnerFromContext for a handler that is certainly
	// behind the middleware.
	MustOwnerFromContext = identity.MustFromContext
	// OperatorCheck is the ActingCheck the engine wires its own sessions
	// with: the person's address must be in YACHT_OPERATORS, and with none
	// named nobody may act. A wrapper building its identity on
	// Accounts.Provider passes it to WithActingCheck to keep impersonation;
	// without it, no session acts as anything.
	OperatorCheck = web.OperatorCheck
	// ActingBanner is the engine's acting notice, for a wrapper drawing its
	// own chrome that wants it somewhere of its choosing.
	ActingBanner = web.ActingBanner
	// NewSingleOwner and NewStaticToken are the engine's own providers, for a
	// wrapper that wants one of them in some deployments.
	NewSingleOwner = identity.NewSingleOwner
	NewStaticToken = identity.NewStaticToken
)

// Overrides are what a wrapping application supplies. Every field is optional;
// nil means the engine's own.
type Overrides struct {
	// Version is what the dashboard reports. cmd/yacht sets it at build time.
	Version string

	// Logger, or the engine's own text logger at the configured level.
	Logger *slog.Logger

	// Slots is the chrome: brand, navigation, header tools, banner.
	Slots SlotProvider

	// Identity resolves who a request acts as. Given the engine so it can
	// build on Accounts, which exist by the time it is called.
	Identity func(e *Engine) (IdentityProvider, error)

	// Mailer delivers sign-in links and invitations.
	Mailer Mailer

	// Orchestrator runs workloads; nil connects to the configured cluster.
	Orchestrator Orchestrator

	// Extra is routes mounted inside the engine's role gates.
	Extra ExtraRoutes

	// WakerBrand is the product's name where Slots cannot be asked: the
	// waking-up page, served on a sleeping app's own hostname to its
	// visitors, and the mail the engine sends — sign-in, sign-up and
	// invitation links. Empty is the engine's own name.
	WakerBrand string

	// MailBrand is the name every mail's footer signs with, when it should
	// say more than WakerBrand: "datahuru (beta)", say, while the subjects,
	// the From name and the waking-up page keep the plain name. Empty is
	// WakerBrand.
	MailBrand string

	// MailIntro is a paragraph for the end of the mails that introduce the
	// product to somebody new — a sign-up link, an invitation, and a
	// wrapper's own welcome when it marks it Introduces. Empty adds nothing.
	MailIntro string

	// SignUpLead and SignUpNext are the sign-up page's words: the line under
	// its title, and what happens after its button is pressed. Empty is the
	// engine's own. See web.Options.
	SignUpLead string
	SignUpNext string

	// PlatformVariablePrefix begins the variables every app is given at
	// deploy — PUBLIC_DOMAIN, PRIVATE_DOMAIN, SERVICE_NAME, PROJECT_NAME — so
	// a product names them after itself: "DATAHURU_" gives an app
	// DATAHURU_PUBLIC_DOMAIN. Empty is the engine's own, "YACHT_". A name a
	// shell would refuse to export is refused at startup.
	PlatformVariablePrefix string

	// Routes is told when an app's hostnames or region change, or a region's
	// edge does — for a wrapper that writes DNS so each app's traffic enters
	// at its region's edge. Called after the change commits, off the request
	// path; a hint, so the wrapper also reconciles from Engine.Routes.
	Routes RouteObserver

	// OnPanic is told of each panic in background work — a loop of Start's,
	// a deploy, a wake, a webhook's delivery — for a wrapper that tells its
	// operators. The engine has already logged it, with its stack, and starts
	// a loop again itself. Called off the work's path, so it may be slow.
	OnPanic func(Panic)
	// OnStuck is told of a loop that has gone quiet: it hangs, which is no
	// panic, and only a restart of the process moves it. It is logged with
	// where it hangs first. Called again each time it has been as long once
	// more, on a goroutine of its own.
	OnStuck func(Stuck)

	// Admit is asked before every deploy the engine admits — by a person, a
	// token, a Git host, a queued push, a pull request's environment, a
	// template — before anything is written for it and with no lock held.
	// It returns nil to admit, or an *AdmitRefusal to refuse with a sentence
	// shown to whoever asked: on the dashboard, in the API's error, or as
	// "Ignored — …" beside a Git host's delivery. A refused queued push is
	// dropped. Any other error, or no answer within AdmitTimeout, fails the
	// deploy with ErrAdmissionUnavailable and goes only to the log. Nil
	// admits every deploy. See AdmitRequest for what it is told, and the
	// README for what is not asked.
	Admit AdmitFunc

	// Usage prices a project for its settings page: what it has cost this
	// month and what the month will come to. The engine has no prices, so
	// without one the section is left out. See UsageMeter.
	Usage UsageMeter

	// TokenPrefix begins every API token the engine issues, so a secret
	// scanner can recognise one pasted where it should not be. Empty is the
	// engine's own, "yacht_"; a product sets its own name.
	TokenPrefix string

	// CLIName is what the product's CLI is called — the binary its users
	// type — so the token pages say "datahuru up" rather than the engine's
	// name. Empty is "yacht", cmd/yacht-cli's own.
	CLIName string

	// TeamHref is where the Admin console's command palette sends an
	// operator for a team: a wrapper's page for a customer, say. Nil is the
	// engine's own team page.
	TeamHref func(id string) string

	// AfterMigrate runs once the engine's schema is current, for a wrapper's
	// own migrations. They share the database; a wrapper keeps its own goose
	// version table so the two histories never collide.
	AfterMigrate func(ctx context.Context, pool *pgxpool.Pool) error
}

// Engine is a composed, not yet running, Yacht.
type Engine struct {
	Config Config
	Log    *slog.Logger
	Pool   *pgxpool.Pool

	Orchestrator Orchestrator
	// Accounts is nil when accounts are off (no YACHT_BASE_URL).
	Accounts *Accounts
	Mailer   Mailer
	// MailStatus is the record of what Mailer sent and what failed, nil with
	// accounts off.
	MailStatus *mailstatus.Store
	Identity   IdentityProvider
	// Keeper is non-nil only with YACHT_SECRET_KEY set; Keeper.Configured
	// reports which, and is safe on nil.
	Keeper *Keeper
	Apps   *Apps
	Server *Server

	// Tokens is the API's credentials, nil with accounts off; Audit the
	// team's record of who did what; Webhooks a project's, nil without a
	// secret key to seal them with.
	Tokens   *apitoken.Service
	Audit    *audit.Log
	Webhooks *webhook.Service

	// Guard runs background work so that a panic in it is logged, told to
	// Overrides.OnPanic, and goes no further. A wrapper runs its own loops
	// with it: go e.Guard.Loop(ctx, "invoices", run).
	Guard Guard

	resolver domain.Resolver
	// egress counts what apps sent to the internet: the metrics store, or
	// nil on an install without one.
	egress egressCounter
	// registry is Settings › Registry's store, which SetRegistry writes too.
	registry *registry.Store
}

// Run composes the engine and serves it until ctx ends.
func Run(ctx context.Context, cfg Config, ov Overrides) error {
	e, err := New(ctx, cfg, ov)
	if err != nil {
		return err
	}
	defer e.Close()
	return e.Serve(ctx)
}

// New composes the engine: migrates and connects the database, connects the
// cluster, and builds every service and the dashboard. Nothing runs yet;
// Start or Serve does that.
func New(ctx context.Context, cfg Config, ov Overrides) (*Engine, error) {
	log := ov.Logger
	if log == nil {
		log = NewLogger(cfg.Debug)
	}
	version := ov.Version
	if version == "" {
		version = "dev"
	}
	log.Info("starting yacht",
		slog.String("version", version),
		slog.String("config", cfg.String()),
	)
	if err := app.ValidatePlatformVariablePrefix(ov.PlatformVariablePrefix); err != nil {
		return nil, err
	}

	if err := store.WaitForDatabase(ctx, cfg.DatabaseURL, time.Minute, log); err != nil {
		return nil, err
	}
	if err := store.Migrate(ctx, cfg.DatabaseURL, log); err != nil {
		return nil, err
	}
	pool, err := store.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	e := &Engine{Config: cfg, Log: log, Pool: pool, Guard: Guard{Log: log, OnPanic: ov.OnPanic, OnStuck: ov.OnStuck}}
	if ov.AfterMigrate != nil {
		if err := ov.AfterMigrate(ctx, pool); err != nil {
			pool.Close()
			return nil, err
		}
	}

	if err := e.compose(ctx, ov, version); err != nil {
		pool.Close()
		return nil, err
	}
	return e, nil
}

func (e *Engine) compose(ctx context.Context, ov Overrides, version string) error {
	cfg, log := e.Config, e.Log

	e.Orchestrator = ov.Orchestrator
	if e.Orchestrator == nil {
		e.Orchestrator = newOrchestrator(ctx, cfg, log)
	}

	if cfg.AccountsEnabled() {
		e.Accounts = account.NewService(e.Pool, log)
		e.Mailer = ov.Mailer
		if e.Mailer == nil {
			m, err := newMailer(cfg, log)
			if err != nil {
				return err
			}
			e.Mailer = m
		}
		// Every mail is recorded, so Settings can say whether mail is getting
		// out, and signed with the install's footer and Reply-To, whoever
		// composed it — the engine or the product wrapping it.
		e.MailStatus = mailstatus.New(e.Pool, log)
		e.Mailer = notify.WithBranding(e.MailStatus.Wrap(e.Mailer), notify.Footer{
			Brand:   cmp.Or(ov.MailBrand, ov.WakerBrand, web.DefaultBrandName),
			Company: cfg.MailCompany,
			Website: cfg.MailWebsite,
			Intro:   ov.MailIntro,
		}, cmp.Or(cfg.MailReplyTo, cfg.CloudflareEmailReplyTo))
	}

	if ov.Identity != nil {
		ident, err := ov.Identity(e)
		if err != nil {
			return err
		}
		e.Identity = ident
	} else {
		ident, err := newIdentity(cfg, e.Accounts, log)
		if err != nil {
			return err
		}
		e.Identity = ident
	}

	if cfg.SecretKey != "" {
		keeper, err := secret.NewKeeper(cfg.SecretKey, cfg.SecretKeyPrevious...)
		if err != nil {
			return err
		}
		e.Keeper = keeper
		log.Info("secret key loaded",
			slog.String("key_id", keeper.ActiveKeyID()),
			slog.Int("retired_keys_held", len(keeper.KeyIDs())-1))
	} else {
		log.Warn("no YACHT_SECRET_KEY set — environment variables can be stored, " +
			"but marking one secret will be refused rather than stored readable; " +
			"generate a key with `openssl rand -base64 32`")
	}

	// The registry holds a push credential, so building images needs a key
	// to seal it with; resolving a manifest needs none.
	var images app.Images
	var manifests app.Manifests
	var builder app.Builder
	// What the engine reaches on a team's behalf: validated at Load, read
	// again here for the policy itself.
	outbound, err := cfg.Outbound()
	if err != nil {
		return err
	}
	registryStore := registry.New(e.Pool, e.Keeper, log)
	registryStore.SetOutbound(outbound)
	e.registry = registryStore
	manifests = registryStore
	if e.Keeper.Configured() {
		images = registryStore
		if b, ok := e.Orchestrator.(orchestrator.Builder); ok {
			builder = b
		}
	}

	e.resolver = domain.AuthoritativeResolver{Fallback: domain.NetResolver{}}
	if cfg.DNSResolver != "" {
		e.resolver = domain.NewDirectResolver(cfg.DNSResolver)
		log.Info("custom domains are resolved by one configured server",
			slog.String("resolver", domain.ResolverName(e.resolver)))
	}

	waker, err := wakerEndpoint(cfg, log)
	if err != nil {
		return err
	}
	gh, err := gitHubApp(cfg, log)
	if err != nil {
		return err
	}

	// Validated at Load; read again here only to have the numbers.
	proxyFirst, proxyLast, err := cfg.TCPProxyRange()
	if err != nil {
		return err
	}
	// Validated with the rest of the configuration, so this cannot fail on a
	// Config that Load returned; a wrapper's hand-built one gets the reason.
	backups, err := cfg.BackupStore()
	if err != nil {
		return err
	}
	if backups != nil {
		log.Info("database backups go to a bucket", slog.String("bucket", backups.Where()))
	} else {
		log.Info("database backups are kept on a volume beside each database — " +
			"set YACHT_BACKUP_S3_* to keep them off the cluster")
	}

	buckets, err := cfg.BucketStore()
	if err != nil {
		return err
	}
	if buckets != nil {
		log.Info("buckets are made on the install's object store", slog.String("endpoint", buckets.Endpoint))
	}

	// A project's webhooks need the key for the headers and secret they
	// keep, and are told about deploys by the app service built next.
	e.Audit = audit.New(e.Pool, log)
	var events app.EventSink
	if e.Keeper.Configured() {
		e.Webhooks = webhook.New(e.Pool, e.Keeper, e.Orchestrator, log, webhook.Options{
			BaseURL: cfg.BaseURL, Brand: cmp.Or(ov.WakerBrand, web.DefaultBrandName),
			Outbound: outbound, OnPanic: ov.OnPanic,
		})
		events = e.Webhooks
	}
	// Uploaded source is fetched by the build from the engine itself; with
	// no address to give the build there is no way to, and `up` says so.
	var sourceFetch string
	if base := cmp.Or(cfg.BuildSourceURL, cfg.BaseURL); base != "" {
		sourceFetch = base + web.APIPrefix + "/build-sources"
	}

	var onBackupFailed func(context.Context, app.BackupFailure)
	if len(cfg.Operators) > 0 && cfg.MailTransport() != "log" && e.Mailer != nil {
		operators := slices.Clone(cfg.Operators)
		baseURL := strings.TrimRight(cfg.BaseURL, "/")
		onBackupFailed = func(ctx context.Context, f app.BackupFailure) {
			reason := cmp.Or(strings.TrimSpace(f.Reason), "unknown error")
			var body strings.Builder
			fmt.Fprintf(&body, "The scheduled daily backup for database %q (team %s) failed.\n\n", f.AppName, f.OwnerID)
			fmt.Fprintf(&body, "Reason:\n%s\n\n", reason)
			body.WriteString("The scheduler will retry automatically in 1 hour (up to 3 attempts per day).")
			msg := notify.Message{
				Subject:  "Scheduled database backup failed: " + f.AppName,
				TextBody: body.String(),
				Reason:   "you are listed as an operator for this install",
			}
			if baseURL != "" {
				msg.Action = &notify.Action{Label: "Open dashboard", URL: baseURL}
			}
			for _, to := range operators {
				msg.To = to
				if err := e.Mailer.Send(ctx, msg); err != nil {
					log.Warn("notify operator of failed backup",
						slog.String("to", to), slog.String("app", f.AppName), slog.String("error", err.Error()))
				}
			}
		}
	}

	platformZones, platformNames := cfg.PlatformHosts()
	e.Apps = app.NewService(e.Pool, e.Orchestrator, log, app.Options{
		Outbound:            outbound,
		BackupS3:            backups,
		Buckets:             buckets,
		BackupToolImage:     cfg.BackupToolImage,
		OnBackupFailed:      onBackupFailed,
		Builder:             builder,
		Images:              images,
		Manifests:           manifests,
		DatabaseReleases:    &dbrelease.Postgres{},
		MaxConcurrentBuilds: cfg.MaxConcurrentBuilds,
		MaxBuildLogBytes:    cfg.MaxBuildLogBytes,
		AppDomain:           cfg.AppDomain,
		WildcardTLS:         cfg.WildcardTLS,
		CertIssuer:          cfg.CertIssuer,
		TCPProxyHost:        cfg.TCPProxyHost,
		TCPProxyPortFirst:   proxyFirst,
		TCPProxyPortLast:    proxyLast,
		Keeper:              e.Keeper,
		ReservedDomains:     cfg.ReservedDomains,
		PlatformZones:       platformZones,
		PlatformNames:       platformNames,
		AllowedDomains:      cfg.ReservedDomainsAllow,
		Resolver:            e.resolver,
		Waker:               waker,
		WakeTimeout:         cfg.WakeTimeout,
		DefaultRegion:       cfg.DefaultRegion,
		Routes:              ov.Routes,
		Admit:               ov.Admit,
		OnPanic:             ov.OnPanic,
		GitHub:              gh,
		StageChanges:        cfg.StageChanges,
		// The wrapper's product name, where an app reads what the
		// platform tells it: DATAHURU_PUBLIC_DOMAIN rather than the engine's.
		PlatformVariablePrefix: ov.PlatformVariablePrefix,
		Events:                 events,
		SourceFetchURL:         sourceFetch,
	})

	// Yacht cannot check that the ingress controller actually has a default
	// certificate: there is no API for "what will you serve for an unknown
	// host". Without one, apps are served the wrong certificate rather than
	// failing, so the one thing available is to say so plainly at startup.
	if cfg.WildcardTLS {
		log.Info("wildcard TLS enabled — platform hostnames are served from the "+
			"ingress controller's default certificate; Yacht cannot verify one is "+
			"configured",
			slog.String("app_domain", cfg.AppDomain))
	}
	if cfg.CertIssuer != "" {
		log.Info("custom domains are issued certificates",
			slog.String("cluster_issuer", cfg.CertIssuer),
			slog.String("needs", "public port 80 reaching the cluster, not redirected to HTTPS"))
	}
	if cfg.AppDomain != "" {
		log.Info("per-app hostnames enabled",
			slog.String("app_domain", cfg.AppDomain),
			slog.String("dns", "point *."+cfg.AppDomain+" and *.up."+cfg.AppDomain+" at this cluster"))
	}
	if cfg.TCPProxyHost != "" {
		log.Info("tcp proxies enabled",
			slog.String("host", cfg.TCPProxyHost),
			slog.String("ports", cfg.TCPProxyPorts),
			slog.String("needs", "those ports open to the internet on every machine"))
	}

	if err := e.Apps.EnsureOwner(ctx, cfg.OwnerID, cfg.OwnerName, ""); err != nil {
		return err
	}

	opts := web.Options{
		Orchestrator: e.Orchestrator,
		Identity:     e.Identity,
		Apps:         e.Apps,
		Slots:        ov.Slots,
		Extra:        ov.Extra,
		Operators:    cfg.Operators,
		// Accounts are a credential of their own, so the settings page must not
		// report the install as open to anyone merely because no shared token
		// is set.
		Authenticated: cfg.AccountsEnabled() || !cfg.Unauthenticated(),
		Version:       version,
		AppDomain:     cfg.AppDomain,
		WildcardTLS:   cfg.WildcardTLS,
		Logger:        log,
		Nets:          e.Apps,
		Hooks:         e.Apps,
		Logs:          e.Apps,
		Quotas:        e.Apps,
		Capacity:      e.Apps,
		Sleep:         e.Apps,
		Regions:       e.Apps,
		WakerBrand:    ov.WakerBrand,
		Audit:         e.Audit,
		CLIName:       ov.CLIName,
		TeamHref:      ov.TeamHref,
	}
	if e.Webhooks != nil {
		opts.Webhooks = e.Webhooks
	}
	if gh != nil {
		opts.GitHub = e.Apps
	}

	// Every replica derives the same flash key from the secret key, so the page
	// after a redirect shows its message whichever replica serves it.
	if e.Keeper.Configured() {
		key, err := e.Keeper.DeriveKey(web.FlashKeyPurpose)
		if err != nil {
			return fmt.Errorf("flash key: %w", err)
		}
		opts.FlashKey = key
	}

	// The add-node surface only exists where a token could actually be sealed.
	// Without a key the page could store nothing and hand out nothing, so it is
	// left off the router entirely rather than shown and refused. Stacks and
	// the registry are off for the same reason: each holds a credential.
	if e.Keeper.Configured() {
		opts.Joiner = cluster.New(e.Pool, e.Keeper, log)
		opts.Stacks = e.Apps
		opts.Registries = registryStore
	} else {
		log.Info("add-node and the image registry are off — " +
			"set YACHT_SECRET_KEY to store a cluster join token or registry password")
	}

	if cfg.AccountsEnabled() {
		e.Tokens = apitoken.New(e.Pool, log, ov.TokenPrefix)
		opts.Tokens = e.Tokens
		opts.Accounts = e.Accounts
		opts.Mailer = e.Mailer
		opts.MailStatus = e.MailStatus.Status
		opts.BaseURL = cfg.BaseURL
		opts.MagicLinkTTL = cfg.MagicLinkTTL
		opts.SessionTTL = cfg.SessionTTL
		// The team the install has been running as. The first person to sign in
		// inherits it, so the apps already deployed under YACHT_OWNER_ID stay
		// reachable instead of belonging to an owner nobody can authenticate as.
		opts.BootstrapTeamID = cfg.OwnerID
		opts.BootstrapTeamName = cfg.OwnerName
		opts.MailTransport = cfg.MailTransport()
		opts.BootstrapEmail = cfg.OwnerEmail
		opts.OpenSignup = cfg.OpenSignup
		opts.Turnstile = turnstile.New(cfg.TurnstileSiteKey, cfg.TurnstileSecret)
		if cfg.OpenSignup && !opts.Turnstile.Enabled() {
			log.Warn("sign-up is open and its form has no bot check — " +
				"set YACHT_TURNSTILE_SITE_KEY and YACHT_TURNSTILE_SECRET")
		}
		opts.RequestAccessURL = cfg.RequestAccessURL
		opts.SignUpLead, opts.SignUpNext = ov.SignUpLead, ov.SignUpNext
		warnNobodyRunsTheInstall(ctx, cfg, e.Accounts, log)
	}

	logs, metrics, err := attachObserve(&opts, cfg, log)
	if err != nil {
		return err
	}
	// An app's HTTP log from the store, which keeps the ingress
	// controller's access log after the controller has rotated it away.
	// Only a store that is there, for the reason given for metrics below.
	if logs != nil {
		e.Apps.UseRequestLog(logs, cfg.LogsRetention)
	}
	// Set only with a store: a nil *observe.MetricStore in the interface
	// would be a store that is there, and Egress could not say there is none.
	if metrics != nil {
		e.egress = metrics
	}
	opts.Usage = ov.Usage

	srv, err := web.New(opts)
	if err != nil {
		return err
	}
	e.Server = srv
	return nil
}

// Capacity is the install's room now, for a wrapper deciding what it can
// still sell: how many more of a plan fit is Free divided by the plan's size,
// per resource, taking the smallest. The machines are read from the cluster at
// most every 30 seconds; what the teams have committed is read as it stands.
//
// Known false means the cluster could not be read — nothing is being refused
// for capacity then, and a wrapper should not advertise room it cannot see.
// RoomShort is the one field fit to turn into something a customer is shown.
//
// Buckets is the bucket store's room, apart from the policy: its disk is read
// from the store at most every 30 seconds, and Buckets.Known false means it
// could not be.
func (e *Engine) Capacity(ctx context.Context) (CapacitySnapshot, error) {
	return e.Apps.Capacity(ctx)
}

// Routes is every hostname the install answers — each app's issued address
// and every domain a team brought — with the region the app lives in and that
// region's edge. For a wrapper writing DNS so that an app's traffic enters at
// its region's edge: it reconciles from this on a timer, and sooner when
// Overrides.Routes says something changed. On an install with no regions
// every Region is empty and every Edge zero.
func (e *Engine) Routes(ctx context.Context) ([]Route, error) {
	return e.Apps.Routes(ctx)
}

// NetworkIsolation is the network isolation in force. False when the
// orchestrator enforces none.
func (e *Engine) NetworkIsolation() (Isolation, bool) {
	iso, ok := e.Orchestrator.(orchestrator.NetworkIsolator)
	if !ok {
		return Isolation{}, false
	}
	return iso.Isolation(), true
}

// SetNetworkIsolation changes the network isolation while the engine runs,
// and brings every namespace into line with it before returning. For a
// wrapper whose operator sets it from a page: YACHT_NETWORK_ISOLATION and
// YACHT_EGRESS_ALLOW are then only where it starts, and with several
// replicas the wrapper keeps the setting where each of them reads it and
// calls this on every one.
func (e *Engine) SetNetworkIsolation(ctx context.Context, i Isolation) error {
	iso, ok := e.Orchestrator.(orchestrator.NetworkIsolator)
	if !ok {
		return ErrNoNetworkIsolation
	}
	return iso.SetIsolation(ctx, i)
}

// Handler is the dashboard, with the wrapper's extra routes mounted.
func (e *Engine) Handler() http.Handler { return e.Server.Handler() }

// Waker is the handler a sleeping app's hostnames are routed to: it wakes the
// app, holds or answers the request, and hands it on. Serve runs it on
// Config.WakerListenAddr() beside the dashboard; a wrapper serving the
// dashboard itself serves this there too, on a listener of its own — never on
// the dashboard's, since it answers any hostname the cluster sends it.
func (e *Engine) Waker() http.Handler { return e.Server.Waker() }

// Start runs the engine's background work until ctx ends: the operation
// worker that admits and executes deploys, the reconcilers, the domain
// checker, and request logging. Every loop is safe to run in several
// processes at once, so a wrapper may run replicas, and one that panics is
// started again without the others noticing: see Guard.
func (e *Engine) Start(ctx context.Context) {
	apps, log := e.Apps, e.Log
	loop := func(job string, run func(context.Context)) { go e.Guard.Loop(ctx, job, run) }

	// Sends a project's webhooks, and watches the apps they listen to for
	// crashing. Both claim their work in the database, so every replica may
	// run them. And drops uploaded source no build is going to read.
	if e.Webhooks != nil {
		loop("webhook deliveries", e.Webhooks.Run)
		loop("crash watch", e.Webhooks.WatchCrashes)
	}
	loop("upload janitor", apps.RunUploadJanitor)

	// Settles builds whose process went away — a restart mid-build, or a
	// replica that stopped. Level-triggered against the Job rather than driven
	// by anything this process remembers, so it is correct after a restart and
	// correct when several replicas run it at once.
	loop("release backfill", apps.RunReleaseBackfill)
	loop("deploy admission", apps.RunOperationAdmission)
	loop("build reconciler", apps.RunReconciler)
	loop("app reconciler", apps.RunAppReconciler)

	// Counts each app's requests and puts the idle ones to sleep, where the
	// install has a waker to wake them again.
	loop("app sleeper", apps.RunSleeper)

	// Records finished database backups and starts the daily ones that are
	// due. Every replica may run it: the database admits one running job per
	// app, so two replicas starting the same night's backup start one.
	loop("database backups", apps.RunBackupScheduler)
	// Gives a new object store's node its place, then measures every bucket.
	loop("buckets", func(ctx context.Context) {
		apps.RunBuckets(ctx, cmp.Or(e.Config.DefaultRegion, "default"))
	})

	// Records the region of every app made before regions existed, where it
	// can be told, and does nothing on an install with none. Recording only:
	// an app's pods learn their region at its next apply.
	loop("region backfill", apps.RunRegionBackfill)

	// Proves claimed custom domains without anybody pressing anything. What a
	// name resolves to is a fact any replica can look up.
	loop("custom domains", domain.NewChecker(e.Pool, e.resolver, apps, log).
		Reserving(apps.CustomDomainReservations).Guarded(e.Guard).Run)

	// Gives each app its siblings' private names, and isolates its namespace
	// to its project. Every replica may run it: what it writes is the same
	// from any of them.
	loop("private networks", apps.RunPrivateNetworks)

	// Every namespace made before isolation existed, or before its mode
	// changed, is brought into line now rather than at its next deploy. In a
	// goroutine for the same reason as the request log below.
	if iso, ok := e.Orchestrator.(orchestrator.NetworkIsolator); ok {
		e.Guard.Go("network isolation", func() {
			if err := iso.EnsureIsolation(ctx); err != nil {
				log.Error("could not put network isolation in place", slog.String("error", err.Error()))
			}
		})
	}

	// Request logging on by default: an app whose traffic is not being
	// recorded is an app nobody can debug. In a goroutine because it talks to
	// the cluster, and an unreachable API server must delay the dashboard
	// coming up, not stop it.
	e.Guard.Go("request logging", func() { apps.EnsureHTTPLogs(ctx) })

	// Advances node retirements: one app moved at a time, each after the last
	// has finished. Read from the cluster on every pass, so a retirement
	// resumes after a restart and replicas make the same choice.
	if r, ok := retire.For(e.Orchestrator, log); ok {
		loop("node retirement", r.Guarded(e.Guard).Run)
	}
}

// Serve starts the background work and serves the dashboard on the configured
// address until ctx ends, then shuts down within the configured timeout. With
// a waker configured it serves that too, on its own address; either listener
// failing stops both.
func (e *Engine) Serve(ctx context.Context) error {
	e.Start(ctx)
	wakerAddr := e.Config.WakerListenAddr()
	if wakerAddr == "" {
		return ServeHTTP(ctx, e.Config.Addr, e.Handler(), e.Config.ShutdownTimeout, e.Log)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 2)
	go func() {
		errs <- ServeHTTP(ctx, e.Config.Addr, e.Handler(), e.Config.ShutdownTimeout, e.Log)
	}()
	go func() {
		errs <- ServeHTTP(ctx, wakerAddr, e.Waker(), e.Config.ShutdownTimeout,
			e.Log.With(slog.String("listener", "waker")))
	}()
	err := <-errs
	cancel()
	if second := <-errs; err == nil {
		err = second
	}
	return err
}

// Close releases the database pool. Run does this itself.
func (e *Engine) Close() { e.Pool.Close() }

// ServeHTTP serves handler on addr until ctx ends. Exposed for a wrapper that
// composes the engine's handler into a larger one and serves that instead.
func ServeHTTP(
	ctx context.Context, addr string, handler http.Handler, shutdown time.Duration, log *slog.Logger,
) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", slog.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdown)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	log.Info("stopped")
	return nil
}

// NewLogger is the engine's own logger: text, to stdout, debug when asked.
func NewLogger(debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

// newOrchestrator connects to a cluster, or falls back to an in-memory stub.
//
// Falling back rather than exiting is deliberate: a self-hoster should be able
// to start the dashboard, see a clear "cluster unreachable" state, and fix
// their kubeconfig from there — rather than face a process that refuses to
// boot and a log line they have to find.
func newOrchestrator(ctx context.Context, cfg Config, log *slog.Logger) Orchestrator {
	// Validated with the rest of the configuration, so this cannot fail here.
	iso, _ := cfg.Isolation()
	orch, err := k8s.New(ctx, k8s.Config{
		InCluster:  cfg.KubeInCluster,
		Kubeconfig: cfg.Kubeconfig,
		Isolation:  iso,
	}, log)
	if err == nil {
		log.Info("connected to cluster")
		return orch
	}
	log.Warn("cluster unreachable — starting with an in-memory orchestrator; "+
		"deploys will not reach a cluster until this is fixed",
		slog.String("error", err.Error()),
	)
	return orchestrator.NewNoop()
}

// wakerEndpoint is where sleeping apps' hostnames are routed, nil when the
// install has no waker — and then no app sleeps, which is said once here.
func wakerEndpoint(cfg Config, log *slog.Logger) (*orchestrator.WakerEndpoint, error) {
	if cfg.WakerAddr == "" {
		log.Info("apps cannot sleep — set YACHT_WAKER_ADDR to an address the cluster " +
			"reaches the engine at to let idle apps scale to zero and wake on their next request")
		return nil, nil
	}
	ip, port, err := cfg.Waker()
	if err != nil {
		return nil, err
	}
	log.Info("apps can sleep when idle — a sleeping app's hostnames route to the waker",
		slog.String("waker", cfg.WakerAddr), slog.String("listen", cfg.WakerListenAddr()),
		slog.String("needs", "the ingress controller's pods reaching "+cfg.WakerAddr))
	return &orchestrator.WakerEndpoint{IP: ip, Port: port}, nil
}

// warnNobodyRunsTheInstall says so at startup when the install's operators
// could be nobody. With YACHT_OPERATORS empty they are the owners of the
// install's own team, and that team gets its owner only from
// YACHT_OWNER_EMAIL: with neither, or with the team unowned, no page an
// operator needs can be reached, and nothing else would say why.
func warnNobodyRunsTheInstall(ctx context.Context, cfg Config, accounts *Accounts, log *slog.Logger) {
	if len(cfg.Operators) > 0 || accounts == nil {
		return
	}
	members, err := accounts.ListMembers(ctx, cfg.OwnerID)
	if err != nil {
		log.Warn("could not check who runs the install", slog.String("error", err.Error()))
		return
	}
	owned := slices.ContainsFunc(members, func(m account.Member) bool { return m.Role == account.RoleOwner })
	switch {
	case !owned && cfg.OwnerEmail == "":
		log.Warn("nobody runs this install: YACHT_OPERATORS is empty, so its operators are the "+
			"owners of its own team, which has none, and YACHT_OWNER_EMAIL is empty, so nobody "+
			"can become one — set YACHT_OPERATORS, or YACHT_OWNER_EMAIL and sign in as it",
			slog.String("team", cfg.OwnerID))
	case !owned:
		log.Warn("nobody runs this install yet: YACHT_OPERATORS is empty, so its operators are "+
			"the owners of its own team, which has none until YACHT_OWNER_EMAIL signs in",
			slog.String("team", cfg.OwnerID), slog.String("owner_email", cfg.OwnerEmail))
	case cfg.OwnerEmail == "":
		log.Warn("YACHT_OPERATORS and YACHT_OWNER_EMAIL are both empty: the install's operators are "+
			"its own team's owners, and if that team loses them nobody can be made one — "+
			"set YACHT_OPERATORS", slog.String("team", cfg.OwnerID))
	}
}

// gitHubApp is the install's GitHub App, nil when it has none — and then a
// repository is a pasted URL, which is said once here.
func gitHubApp(cfg Config, log *slog.Logger) (*github.App, error) {
	if !cfg.GitHubAppEnabled() {
		log.Info("no GitHub App — set YACHT_GITHUB_APP_* to let teams connect GitHub " +
			"and build private repositories")
		return nil, nil
	}
	ghc, err := cfg.GitHubApp()
	if err != nil {
		return nil, err
	}
	app, err := github.New(ghc)
	if err != nil {
		return nil, err
	}
	log.Info("GitHub App configured", slog.String("slug", cfg.GitHubAppSlug),
		slog.String("callback", cfg.BaseURL+web.GitHubCallbackPath),
		slog.String("webhook", cfg.BaseURL+web.GitHubHookPath))
	return app, nil
}

func newIdentity(cfg Config, accounts *Accounts, log *slog.Logger) (IdentityProvider, error) {
	if cfg.AccountsEnabled() {
		log.Info("accounts enabled — requests are resolved from a session cookie "+
			"to the team it is acting as",
			slog.String("base_url", cfg.BaseURL),
			slog.String("mail_transport", cfg.MailTransport()),
			slog.Duration("session_ttl", cfg.SessionTTL),
		)
		// With no mail transport configured, sign-in links go to the log. That
		// is the documented break-glass path rather than an accident, but an
		// operator who does not know it will wait for mail that is never sent.
		if cfg.MailTransport() == "log" {
			log.Warn("no mail transport configured — sign-in links will be written " +
				"to this log instead of being sent; set YACHT_SMTP_ADDR, " +
				"YACHT_RESEND_API_KEY or YACHT_CLOUDFLARE_EMAIL_TOKEN to deliver them")
		}
		// Operators may act as a team for support only where they are named.
		// With none named the install's own team's owners read as operators,
		// but acting reaches into every team and is kept for people named for
		// it — so the check approves nobody.
		if len(cfg.Operators) == 0 {
			log.Info("acting as a team is off — name the install's operators in " +
				"YACHT_OPERATORS to let them act as a team for support")
		}
		return accounts.Provider(web.SessionCookie).
			WithActingCheck(web.OperatorCheck(cfg.Operators)), nil
	}

	owner := Owner{ID: cfg.OwnerID, DisplayName: cfg.OwnerName}
	if cfg.Unauthenticated() {
		log.Warn("no YACHT_AUTH_TOKEN set — the dashboard is unauthenticated. " +
			"Only run this way on a trusted network.")
		return identity.NewSingleOwner(owner), nil
	}
	log.Info("shared-token authentication — every caller acts as the single owner",
		slog.String("owner", cfg.OwnerID))
	return identity.NewStaticToken(owner, cfg.AuthToken)
}

// HumanDuration is d as a mail should say it, "15 minutes" rather than Go's
// "15m0s".
func HumanDuration(d time.Duration) string { return notify.Duration(d) }

// MailWhite is a white background as an inline style, colour and image,
// for every surface of a mail's HTMLContent that must stay white in the
// Gmail apps' dark mode. See notify.White.
const MailWhite = notify.White

// MailInk wraps a mail's text — no images, no buttons — so that it keeps its
// colours in the Gmail apps' dark mode. See notify.Ink.
func MailInk(html string) string { return notify.Ink(html) }

// MailButton is a mail's button in background, with its address beneath,
// drawn alike in every client's dark mode. See notify.Button.
func MailButton(a MailAction, background string) string { return notify.Button(a, background) }

func newMailer(cfg Config, log *slog.Logger) (Mailer, error) {
	switch {
	case cfg.SMTPAddr != "":
		return notify.NewSMTP(notify.SMTPConfig{
			Addr:     cfg.SMTPAddr,
			Username: cfg.SMTPUsername,
			Password: cfg.SMTPPassword,
			From:     cfg.SMTPFrom,
		})
	case cfg.ResendAPIKey != "":
		return notify.NewResend(cfg.ResendAPIKey, cfg.ResendFrom)
	case cfg.CloudflareEmailToken != "":
		return notify.NewCloudflare(cfg.CloudflareEmailAccountID, cfg.CloudflareEmailToken,
			cfg.CloudflareEmailFrom, cfg.CloudflareEmailReplyTo)
	default:
		log.Warn("no mail transport configured — sign-in links will be written to " +
			"this log, where anyone who can read it can use them")
		return notify.NewLog(log), nil
	}
}

// WithSystemActor marks a context as the wrapper's own doing rather than a
// person's: a deploy made on it is recorded as the system's, and Admit sees
// ActorKind "system". For a wrapper's own calls into Engine.Apps — stopping
// and starting apps, say — so its Admit can tell them from a customer's.
func WithSystemActor(ctx context.Context) context.Context {
	return app.WithActor(ctx, app.Actor{Kind: "system"})
}
