# Yacht

A self-hosted PaaS for Kubernetes. Deploy your app to your own server, with
real Kubernetes underneath rather than a Docker wrapper, and an all-Go control
plane you can read in an afternoon.

Runs on K3s, so a $5 VPS is enough to start.

> [!WARNING]
> **Not ready for production.** Yacht is under active development. Interfaces,
> the database schema, and behaviour all still change without notice, there has
> been no tagged release yet, and none of it has run anywhere long enough to
> have earned your trust.
>
> Run it on something you can afford to lose, and keep backups you have actually
> restored from. Do not put it in front of anything whose downtime or data loss
> would matter.

**What it does today.** You can deploy from a container image or from a Git
repository, give it a domain, attach storage, and watch it from the dashboard.
See [What works today](#what-works-today).

## Why

Existing self-hosted PaaS options mostly wrap Docker Compose or Swarm. That
works until you want health probes, rolling updates, or a second node — at
which point you are fighting the abstraction instead of shipping.

Kubernetes already solves those problems. K3s makes it small enough to run on a
single cheap box. Yacht is a control plane over it that stays out of the way:
every workload is an ordinary Deployment, so `kubectl` keeps working and
nothing you build here is locked in.

## What works today

**Shipping an app**

| | |
|---|---|
| Deploy a container image, with env vars and replicas | ✅ |
| Change the image, port, limits and repository afterwards | ✅ |
| Build and deploy from a Git repository, using buildpacks and an external registry | ✅ |
| Branches read from the remote as you type | ✅ |
| Deploy on push, from GitHub, GitLab, Gitea or Forgejo webhooks | ✅ |
| Connect GitHub through a GitHub App: private repositories, picked rather than pasted, deploying on push with no webhook to set up | ✅ |
| Builds run as an isolated Job, with the log kept | ✅ |
| Build output streamed to the page while it runs | ✅ |
| Push build output to an operator-configured OCI registry | ✅ |
| Scale, redeploy, delete | ✅ |
| Liveness and readiness probes | ✅ |
| Deployment history, with a log per deployment | ✅ |
| Roll back to an earlier release, settings and all | ✅ |
| App logs, and per-request HTTP logs you can search and page | ✅ |
| Live logs, streamed as the container writes them | ✅ |
| Persistent volumes, mounted and expandable | ✅ |
| [Database updates](#updating-a-database): a newer release of the same version in one click, backed up first | ✅ |
| Secrets sealed at rest, kept out of the app record | ✅ |
| Deploy a wired stack from a template in one action | ✅ |
| Apps that sleep when idle and wake on the next request | ✅ |

**Reaching it**

| | |
|---|---|
| A hostname per app, served the moment it starts | ✅ |
| Custom domains people bring, proven continuously in the background | ✅ |
| A domain that stops resolving is noticed and withdrawn | ✅ |
| TLS from one shared wildcard certificate, for platform hostnames | ✅ |
| A certificate of its own for every brought domain, from Let's Encrypt | ✅ |
| A TCP proxy — one public port, rewritten to the app's own — for what does not speak HTTP | ✅ |
| Public ports: contiguous TCP and UDP ranges with the same number outside the cluster as in, for media that tells its peers the port | ✅ |

A brought domain cannot be covered by the platform wildcard, so each one is
issued its own certificate through cert-manager, which the installer sets up.
Issuance is HTTP-01: public port 80 has to reach the cluster, and must not be
redirected to HTTPS cluster-wide. The domain's page shows the certificate
arriving, when it expires, and — if it does not arrive — what to check. An
install without cert-manager serves brought domains over plain HTTP, and says
so on the domain rather than leaving the browser to.

What does not speak HTTP is reached in one of two ways. A **TCP proxy** is
one public port per app — a database, say — which the cluster rewrites to the
app's own port, so the app never knows it. **Public ports** are for the
protocols that cannot work that way: WebRTC and SIP media tell their peers
which port to send to, so the number outside the cluster has to be the number
the app listens on. They are allocated in contiguous ranges, TCP or UDP,
one port never shared between two apps, and they are open to the whole
internet with no TLS and no proxy in between — what the app speaks on them is
what the internet hears. Neither passes through the ingress, so neither is
counted in an app's egress. Both are NodePorts, which the machines' firewalls
must let in; public ports answer only on the machine the app's pod runs on,
so the address a peer is given must resolve to every machine, and a deploy
that moves the pod interrupts the media it was carrying. An app holding a
public port never sleeps — nothing but an HTTP request could wake it.

An app can **sleep** when it has had no requests for a while — 30 minutes by
default, never under 5 — set per app or as a team default, and off until
somebody turns it on. It is scaled to zero, its hostnames are routed to the
engine's waker, and the next request wakes it: an API call is held until the
app answers it, a browser sees a small waking-up page that reloads itself.
Idleness is read from Traefik's per-service request counters (its k3s chart
publishes them by default), so nothing sleeps where requests cannot be
counted. The cluster has to reach the waker: set `YACHT_WAKER_ADDR` to this
node's address and a port open to the cluster's pods. A sleeping app's CPU
and memory are sold to others, less a wake reserve the capacity policy keeps
so that a share of the sleepers can wake at once.

The installer defaults to Let's Encrypt's **staging** environment, whose
certificates browsers do not trust. Re-run it with
`--acme-environment production --acme-email you@example.com` once you are ready.

**Running the cluster**

| | |
|---|---|
| Live workload status read from the cluster | ✅ |
| Cluster view — nodes, pods, volumes, events, utilisation | ✅ |
| Per-team quotas on apps, CPU, memory, storage and public ports, set by the operator | ✅ |
| Act as a team for support — named operators only, re-checked every request, bannered on every page, recorded | ✅ |
| Capacity — the cluster's room beside what every team has committed | ✅ |
| Add a node, then cordon, drain, or remove one | ✅ |
| [Servers in more than one place](#servers-in-more-than-one-place), with app replicas spread across them | ✅ |
| [Regions](#regions): each app lives in one, with its volumes and data | ✅ |
| Namespace provisioning with enforced security posture | ✅ |
| A project canvas apps can be arranged on | ✅ |

**Accounts and foundations**

| | |
|---|---|
| Magic-link sign-in, sessions, sign-out everywhere | ✅ |
| Optional password, added and removed from the account page | ✅ |
| Teams with Owner / Admin / Member and invitations | ✅ |
| Identity seam — single owner, bearer token, or session | ✅ |
| Dashboard with pluggable chrome, light and dark | ✅ |
| Postgres schema + embedded migrations | ✅ |

Utilisation percentages need `metrics-server` in the cluster. Without it
everything else still works and those figures read `—` rather than zero.

## Updating a database

A database's Deployments tab says which release it runs and whether a newer
one of the same version is out. PostgreSQL, MySQL, Redis and MongoDB are read
the same way: the version from the database itself where it can be asked, and
what has been published from its image repository's tags, listed at most every
twelve hours and only when somebody opens the tab. PostgreSQL's security
advisories come from postgresql.org on top.

**Update** moves the database to the newest release of the version it runs:
PostgreSQL 16.4 to 16.16, MySQL 8.0.40 to 8.0.44. A tag that follows the
version, such as `postgres:16-alpine`, is pulled again once it names a newer
image; one pinned to a release, such as `postgres:16.4-alpine`, is changed to
the newer release's tag. A database with backups is backed up first, and the
update deploys when the backup has finished; a backup that fails deploys
nothing. The update is a deployment like a redeploy, recorded as
"Update to PostgreSQL 16.16": it passes the same readiness check, keeps the
volume, and is rolled back if the new version does not become ready.

A new major version is never taken in place. PostgreSQL will not start on a
data directory an older major version wrote, and MySQL and MongoDB upgrade one
way only, so the tab only says that one is out. To move to it:

1. Take a backup on the old database's Backups tab, to have one to go back to.
2. Add a new database of the new version beside it.
3. Copy the data across with the engine's own tools: `pg_dump` from the old
   one and `pg_restore` into the new one for PostgreSQL, `mysqldump`,
   `mongodump` and `mongorestore`, or a Redis replica, for the others. A backup
   on the Backups tab restores only into the database it was taken from.
4. Point the apps' variables at the new database, and delete the old one once
   they run.

## Install on a VPS

> **Not installable yet.** This repository is public and the Pages workflow is
> configured to publish only scripts whose exact revision passed CI. However,
> there is no tagged release yet, so the installer has no release assets to
> download. Do not pipe the URL below into a shell until a release is announced;
> until then, use [Quick start](#quick-start).

```bash
curl -sSL https://codeblocktz.github.io/yacht/install.sh | sudo sh
```

Debian or Ubuntu, amd64 or arm64. It installs K3s, Postgres, and Yacht as a
systemd service, then prints the dashboard URL and a token to sign in with.
About ninety seconds on a fresh box.

To install a binary you built — from source, or an application wrapping the
engine — instead of a release, pass it with `--binary` (after `sh -s --` when
piped). It must be a Linux build for the machine's architecture.

To upgrade later:

```bash
curl -sSL https://codeblocktz.github.io/yacht/upgrade.sh | sudo sh
```

That one only swaps the binary and restarts. If the new version does not come
up healthy it puts the old one back, so a bad release costs a restart rather
than an outage. It never changes `/etc/yacht/yacht.env`.

A new install runs with strict [network isolation](#network-isolation): apps
and builds cannot reach cloud metadata, the nodes or the LAN. An install made
before that keeps the `team` isolation it ran on, through the upgrader and
through re-running the installer, and the upgrader says so each time. Moving
it to strict is recommended; [Moving an existing install to
strict](#moving-an-existing-install-to-strict) says what to check first.

> [!IMPORTANT]
> **Upgrading an install with accounts on and `YACHT_OPERATORS` empty.** The
> Admin area, the cluster's pages, the registry and adding, draining and
> removing nodes used to be open to the owner of *any* team. They are now open
> only to the owners of the install's own team, the one `YACHT_OWNER_ID`
> names; the owners of every other team lose them. And with sign-up closed,
> somebody on no team who signs in — removed from theirs, say — is told so
> rather than given an empty team of their own. If the person who runs your
> install is not an owner of that team, or the team has no owner, either name
> them in `YACHT_OPERATORS` (they are given a team of their own if they have
> none), or set `YACHT_OWNER_EMAIL` to their address and have them sign in,
> which makes them the team's owner if it has none. Yacht warns at startup
> when nobody would run the install.

> [!NOTE]
> **Upgrading an install whose apps deploy images from a private registry other
> than the install's own** — one on the LAN or a tailnet: the engine now
> refuses to resolve images at private addresses on a team's behalf, so those
> deploys fail until the registry is named in `YACHT_OUTBOUND_ALLOW`. See
> [What the engine reaches for you](#what-the-engine-reaches-for-you).

| | |
|---|---|
| Binary | `/usr/local/bin/yacht` |
| Config | `/etc/yacht/yacht.env` |
| Service | `systemctl status yacht` |
| Logs | `journalctl -u yacht -f` |

**Back up `/etc/yacht/yacht.env`.** It holds `YACHT_SECRET_KEY`, which seals
your stored secrets and cannot be regenerated — losing it loses them. Re-running
the installer preserves it, and every other generated value, on purpose.

The installer serves the dashboard over plain HTTP, so the token crosses the
network in the clear. Set `YACHT_BASE_URL` and `YACHT_APP_DOMAIN` in the config
and put it behind TLS before you rely on it; until then `ssh -L 8080:127.0.0.1:8080`
is the safer way in.

Both scripts are worth reading before you pipe them to a root shell —
[`install.sh`](install.sh) and [`upgrade.sh`](upgrade.sh) are exactly what those
URLs serve, published straight from this repository.

To remove it all:

```bash
sudo systemctl disable --now yacht
sudo rm -rf /etc/yacht /etc/systemd/system/yacht.service /usr/local/bin/yacht
sudo /usr/local/bin/k3s-uninstall.sh          # only if you want the cluster gone too
sudo -u postgres dropdb yacht && sudo -u postgres dropuser yacht
```

## Servers in more than one place

One install can run on machines from different hosting companies, or
different locations of one, and apps keep running across them without their
owners knowing or caring where.

**A site** is a short name you give a machine when it joins, for where it is:
`dar-a`, `dar-b`. Use one name per place. Yacht stores it in the standard
`topology.kubernetes.io/zone` label, so Kubernetes understands it without
anything extra. A machine with no site is simply a machine; an install in
one place needs none and nothing about it changes.

**Install the server with `--multi-site`.** It has to be decided when the
server is first installed:

```bash
curl -sSL https://codeblocktz.github.io/yacht/install.sh | sudo sh -s -- --multi-site --site dar-a
```

Pod traffic between machines then goes over WireGuard, so it is encrypted
wherever it crosses. K3s' default network assumes one private network and
sends that traffic in the clear. The server's public address is taken from
its default route. If that address is not on one of its interfaces, as behind
NAT or a floating IP, pass it with `--public-ip 203.0.113.10`. A private address
is refused rather than guessed. Every machine needs the kernel's WireGuard,
which any current Debian or Ubuntu has.

The network backend is fixed for the life of a cluster. On a server where K3s
already runs with the default backend, `--multi-site` refuses and explains why
instead of reconfiguring it. Changing it means restarting K3s on every node,
and pods on different machines can't reach each other until that's done.

**Join a machine at another site** from Admin → Nodes → Add node. Set the
server address to the server's **public** address
(`https://203.0.113.10:6443`), fill in the site, and fill in the public address
only if the new machine's is not on its own interface. Then run the command
it gives you.

**Open these ports** between sites. The numbers are
[K3s'](https://docs.k3s.io/installation/requirements#inbound-rules-for-k3s-nodes):

| Port | From | To | For |
|---|---|---|---|
| 6443/tcp | every machine | the server | joining, and the Kubernetes API |
| 51820/udp | every machine | every machine | WireGuard |
| 51821/udp | every machine | every machine | WireGuard over IPv6 |
| 10250/tcp | every machine | every machine | the kubelet: logs, exec, metrics |

**Replicas spread out.** An app with more than one replica prefers to have
them on different machines, and on different sites once any machine has one.
Losing one machine, or everything in one place, then takes some replicas
rather than all of them. These are preferences, not rules. A full site, or an
install on one machine, still runs every replica. Once machines are in more
than one place, give every machine a site, including the first server:
Kubernetes leaves a machine with no site out of spreading by site. Label one
that joined without a site with
`kubectl label node <name> topology.kubernetes.io/zone=<site>`.

What this doesn't do yet:

- **A volume lives on one machine.** An app with a volume runs where its
  volume is and doesn't move to another site. Moving volumes between machines
  is a later piece of work.
- **Traffic enters where DNS points.** Requests reach the cluster at the
  machines your DNS names, and cross over WireGuard to wherever the app runs.
  Entry points at more than one site come later.
- **One server.** The control plane is the one machine you installed first.
  If it goes, running apps keep running, but nothing new deploys until it
  is back. A control plane spread across sites comes later.

## Regions

A site is where a machine is. **A region is where an app lives**: a broader
place holding one or more sites, like `fsn` holding `fsn-a` and `fsn-b`. An
app is placed in a region when it is created, and its pods, its volumes and
its databases stay there. An install whose machines carry no region has
none of this: no field on any form, nothing written on any pod, and nothing
about it changes.

**Label the machines.** A region is the standard
`topology.kubernetes.io/region` label. Fill in *Region* beside *Site* on the
add-node page, pass `--region fsn` to the installer for the server (it also
becomes the install's default region), or label a machine already running
with `kubectl label node <name> topology.kubernetes.io/region=fsn`. Once
there is more than one region, give every machine one.

**Configure each region** under Admin → Regions. The machines say which
regions exist; the page keeps what they can't:

| | |
|---|---|
| Display name | what people choosing a region see |
| Edge | the hostname, and the addresses behind it, where the region's ingress answers |
| StorageClass | what volumes made in the region are provisioned from; empty is the cluster's default |
| Open | whether new apps may be placed there; closing moves nothing |

A region the machines carry and nobody configured is listed as unconfigured
and takes no apps. A configured region with no machine ready can't be chosen
either. The page shows each region's machines, sites, apps and how much of
its room is sold.

**Placing apps.** Every deploy form, a template included, offers the open
regions with a ready machine, defaulting to `YACHT_DEFAULT_REGION`, or else
the first open region. Every pod an app runs carries a *required* node
affinity on its region, beside its team's pool: both have to hold. That
covers its Deployment awake, asleep and waking, and a database, which is an
app like any other. Replicas still spread across the region's sites. Builds
run wherever there is room, since nothing of the app stays where it was
built. The app list and the app's page say where each app lives.

**Volumes.** A volume made in a region is provisioned from the region's
StorageClass, and the class is recorded on the volume, so changing the
region's class later reaches new volumes and never an existing claim (whose
class Kubernetes won't change). The pod's affinity is enough for storage on
the machine the pod runs on, like `local-path`: the volume is created where
the pod is placed. It is not enough for replicated storage like Longhorn,
whose copies are placed by the storage system and not by the scheduler, on
any machine in the cluster. Give such storage one class per region that
keeps its replicas on that region's machines, and name it here.

**Capacity.** Admission holds a change to the room in its own region: the
region's machines, under the capacity policy, against the apps that live
there. A full region refuses, however much room another has. A sleeping app
wakes in its region, into the room the wake reserve kept there. Storage stays
counted for the whole install, because the figure for it is the install's.
Admin → Capacity shows each region.

**Moving an app.** An app without storage can move to another open region
from its settings. It is redeployed there, a new pod ready before the old
one stops, and admitted as if it were new in the target region. An app with
a volume, which every database has, is refused, with the reason: its data is
on the old region's machines. Back it up and restore it into a new app.

**Apps made before regions** are recorded once regions exist, by a pass that
runs at startup and every five minutes until none are left. An app running in
exactly one region is recorded there. One with nothing running and no storage
is recorded in the default region (`YACHT_DEFAULT_REGION`, or the only region
there is). One with storage that isn't running waits, because its volume may
be in any region. Recording restarts nothing: the affinity reaches an app's
pods at its next deploy or settings change. Until it is recorded, an app runs
exactly where it did.

**Traffic and DNS.** Traffic for an app should enter at its region's edge.
Yacht writes no DNS. A custom domain on an app is told to CNAME to its
region's edge (else to the install's target, as before), and a wrapping
application gets what it needs to send everything else there:
`Engine.Routes` lists every hostname — each app's issued address and every
custom domain — with the app's region and that region's edge, and
`Overrides.Routes` is told when an app's hostnames or region change, or a
region's edge does. The notification is a hint; reconcile from `Routes` on a
timer too.

What this doesn't do:

- **An ingress controller per region.** Yacht assumes ingress answers at each
  region's edge; deploying it there is the installer's or the wrapper's job.
- **A waker per region.** A sleeping app's request goes to the engine's one
  waker (`YACHT_WAKER_ADDR`), wherever that is, so waking an app in a far
  region crosses to the waker and back.
- **Moving volumes between regions.** An app with storage stays where it was
  made.
- **Pools in admission.** A change is admitted against its region's room, not
  against its team's pool within it.

## GitHub App

Without one, a repository is a URL somebody pastes, cloned anonymously, so
only a public one builds, and deploying on push means adding a webhook to each
repository by hand. With one, a team connects GitHub on its **Team** page,
chooses which account and repositories GitHub lets the install reach, and
then picks a repository when it deploys, private ones included. A push to it
deploys every app built from it, with no webhook to set up. Pasted URLs and
per-app webhooks go on working beside it.

### Creating the App

One App per install. On GitHub, under **Settings → Developer settings → GitHub
Apps → New GitHub App** (an organisation's settings, for an App the
organisation owns):

| Setting | Value |
|---|---|
| GitHub App name | Anything. Its slug, the name in `github.com/apps/<slug>`, is `YACHT_GITHUB_APP_SLUG` |
| Homepage URL | `<YACHT_BASE_URL>` |
| Callback URL | `<YACHT_BASE_URL>/github/callback` |
| Expire user authorization tokens | On (the default). The user token is used once, to check which installations a person can reach |
| Request user authorization (OAuth) during installation | **On**. This is how the install proves the person connecting an installation can reach it |
| Enable Device Flow | Off |
| Setup URL | None: with the box above on, GitHub sends people to the Callback URL after installing |
| Webhook | Active |
| Webhook URL | `<YACHT_BASE_URL>/hooks/github` |
| Webhook secret | A long random value, which is `YACHT_GITHUB_APP_WEBHOOK_SECRET` (`openssl rand -hex 32`) |
| Repository permissions | **Contents: Read-only**, and **Metadata: Read-only** (GitHub requires it). Nothing else |
| Organization and account permissions | None |
| Subscribe to events | **Push**. Installation and installation-repository events are sent to every App's webhook without subscribing |
| Where can this GitHub App be installed? | **Any account**, so each team can install it on its own account or organisation. **Only on this account** limits it to the App owner's |

Then, on the App's page, note the **App ID** (`YACHT_GITHUB_APP_ID`) and the
**Client ID** (`YACHT_GITHUB_APP_CLIENT_ID`), generate a **client secret**
(`YACHT_GITHUB_APP_CLIENT_SECRET`) and a **private key**, whose `.pem` is
`YACHT_GITHUB_APP_PRIVATE_KEY_FILE`, or its text, newlines written `\n`, is
`YACHT_GITHUB_APP_PRIVATE_KEY`. Set them all and restart; the log says the
App is configured, with the two URLs above.

### What a team does

An admin presses **Connect GitHub** and installs the App on an account or
organisation, choosing its repositories; **Use an existing installation**
connects one that is already there. GitHub sends them back with a code that
only it issues, and the installation is connected only if GitHub's answer to
that code lists it as theirs: an installation id in a URL proves nothing. Two
teams may share an installation, each proving its own access. **Disconnect**
lets go of one.

From then on the deploy form and an app's Source settings offer the
repositories it reaches, and their branches and directories.

### What it holds, and what it does not

- No token is stored. A build mints one when it starts, scoped to the one
  repository with contents: read, and hands it to the clone step alone in a
  Secret that goes with the build. git reads it from that file, so it is not
  in the Job, the checkout, the image, the URL the app records, or the log.
- A push is matched to apps by the repository's id, so a rename changes
  nothing. Deliveries are checked against the webhook secret before they are
  read, and a redelivery deploys nothing twice.
- A repository taken from the installation, an installation suspended or
  uninstalled, or a team disconnecting it, pauses the apps built from it.
  They are not deleted: they keep running on their last image, say why, and
  build again once access is back or another repository is chosen.

Not yet: a commit status or check run on GitHub for each build, which needs
the App to be given Commit statuses or Checks: write.

## Quick start

For development, or to run against a cluster you already have.

Requirements: Go 1.26.6+, Postgres, and a kubeconfig pointing at a cluster.

```bash
git clone https://github.com/codeblocktz/yacht.git
cd yacht

export YACHT_DATABASE_URL="postgres://yacht:yacht@localhost:5432/yacht?sslmode=disable"
export YACHT_KUBECONFIG="$HOME/.kube/config"
export YACHT_AUTH_TOKEN="$(openssl rand -hex 24)"   # omit only on a trusted network

make run
```

Then open <http://localhost:8080>.

Migrations run automatically at startup. If the cluster is unreachable Yacht
still boots and says so on the overview page, so you can fix your kubeconfig
without digging through logs.

Deploying an existing container image needs no registry configuration. Building
from a Git repository does: Yacht does **not** run a registry, so first provide
an external OCI registry and push credential under **Admin → Registry**. For
private registries, a token service on an unrelated registrable domain is
untested and unsupported in this main-based version; current main does not
proactively reject that topology. The manifest-resolution integration will
enforce the stricter boundary: token services use the registry authority for
plain HTTP, or the same registrable domain over TLS. Every K3s node must also be
configured separately to pull from an insecure registry.

A wrapping application that runs a registry of its own can fill the form in
from its configuration with `Engine.SetRegistry`, at every start: the same
checks apply, and settings that have not changed are not written again.

### Configuration

| Variable | Default | Notes |
|---|---|---|
| `YACHT_DATABASE_URL` | — | **Required.** Postgres connection string |
| `YACHT_ADDR` | `:8080` | Listen address |
| `YACHT_KUBECONFIG` | `$KUBECONFIG` | Path to a kubeconfig |
| `YACHT_KUBE_IN_CLUSTER` | `false` | Use the mounted service account instead |
| `YACHT_AUTH_TOKEN` | — | Bearer token. Unset, and with no accounts, means **no authentication** |
| `YACHT_OWNER_ID` | `owner-local` | The team every resource belongs to on a fresh install |
| `YACHT_OWNER_EMAIL` | — | The one address that may sign in before anybody has an account |
| `YACHT_OPEN_SIGNUP` | `false` | Anybody may make an account, on `/sign-up` (linked from the sign-in page): a stranger is mailed a link that creates it, with a team of their own. Closed, `/sign-up` redirects to `YACHT_REQUEST_ACCESS_URL`, or to `/sign-in`, and anybody on no team who signs in — removed from theirs, or invited and signed in without the invitation's link — is told so rather than given a team; only `YACHT_OWNER_EMAIL` is. Requires `YACHT_OPERATORS`, `YACHT_OWNER_EMAIL` and a mail transport. Addresses at disposable mail domains (an embedded list; `make disposable-domains` refreshes it) are refused |
| `YACHT_TURNSTILE_SITE_KEY`, `YACHT_TURNSTILE_SECRET` | — | Cloudflare Turnstile on the sign-in and sign-up forms, one widget per page, checked with siteverify; both or neither. Unset checks nothing |
| `YACHT_APP_DOMAIN` | — | Apps get `<name>.<this>`. Point `*.<this>` at the cluster |
| `YACHT_WILDCARD_TLS` | `false` | Serve those hostnames from the controller's default certificate |
| `YACHT_NETWORK_ISOLATION` | `team` (new installs: `strict`) | Keep teams and projects apart on the network: `team` refuses connections between projects' and teams' apps; `strict` also keeps apps and builds off private addresses — cloud metadata, the nodes, the LAN; `off` writes no policy. The installer and `.env.example` write `strict` for a new install; unset stays `team` so an existing install is not changed by an upgrade. See [Network isolation](#network-isolation) |
| `YACHT_EGRESS_ALLOW` | | Private ranges, as CIDRs, strict isolation still lets apps and builds reach: a registry or bucket on the LAN |
| `YACHT_OUTBOUND_ALLOW` | | Private `host:port`s (preferred), hosts, addresses or CIDRs the engine itself may reach on a team's behalf — a LAN or tailnet registry apps deploy from. See [What the engine reaches for you](#what-the-engine-reaches-for-you) |
| `YACHT_OUTBOUND_DENY` | | Addresses or CIDRs the engine refuses on a team's behalf besides the private ranges |
| `YACHT_OPERATORS` | — | Emails of the people who run the install — the Admin area: teams and their quotas, capacity, nodes, cross-team views, registry, DNS. Empty means the owners of the install's own team (`YACHT_OWNER_ID`), never another team's owner. A named operator on no team is given one of their own when they sign in. Only named operators may act as a team for support; taking an address off the list ends that person's impersonation on their next request |
| `YACHT_CERT_ISSUER` | — | cert-manager ClusterIssuer that gives each custom domain its own certificate. The installer sets `yacht-acme` |
| `YACHT_BASE_URL` | — | Public URL. **Setting it switches sign-in on** |
| `YACHT_SMTP_ADDR` / `YACHT_RESEND_API_KEY` / `YACHT_CLOUDFLARE_EMAIL_TOKEN` | — | How sign-in links are delivered: one of them. None means they go to the log. An SMTP address on port 465 is TLS from the start; any other port uses STARTTLS when the relay offers it. Resend takes `YACHT_RESEND_FROM`; Cloudflare Email Sending's API (HTTPS, where a host blocks 465) takes `YACHT_CLOUDFLARE_EMAIL_ACCOUNT_ID` and `YACHT_CLOUDFLARE_EMAIL_FROM` (and `_REPLY_TO`), and a token with Email Sending: Edit; it sends each message as text and as the same text in HTML |
| `YACHT_WAKER_ADDR` | — | `ip:port` the cluster reaches the waker at. **Setting it lets idle apps sleep.** The waker listens on its own port, never the dashboard's |
| `YACHT_TCP_PROXY_HOST` | — | The name people connect to for an app's TCP proxy — any name resolving to the machines. Empty switches TCP proxies off |
| `YACHT_TCP_PROXY_PORTS` | `30000-30085` | The range proxies are given. They are NodePorts, so within the cluster's NodePort range, and every machine's firewall must let them in |
| `YACHT_PUBLIC_PORTS` | — | The range public ports are allocated from, for media protocols that tell their peers the port they listen on (WebRTC, SIP). Empty switches the feature off. NodePorts like the proxy range, never overlapping it, and only the machine running the app's pod answers. Requires `YACHT_TCP_PROXY_HOST` |
| `YACHT_WAKE_TIMEOUT` | `60s` | How long a wake may take before the app goes back to sleep |
| `YACHT_STAGE_CHANGES` | `true` | Edits to an app's variables and to the settings that roll out wait for **Deploy** on the canvas's changes bar rather than deploying as each is saved. `false` deploys every save at once |
| `YACHT_DEFAULT_REGION` | — | The [region](#regions) new apps go to when nobody chooses, and that apps made before regions are recorded in. Empty leaves it to the open regions. Ignored while no node carries a region |
| `YACHT_GITHUB_APP_ID`, `_SLUG`, `_PRIVATE_KEY` (or `_PRIVATE_KEY_FILE`), `_WEBHOOK_SECRET`, `_CLIENT_ID`, `_CLIENT_SECRET` | — | The install's [GitHub App](#github-app): teams connect it to build private repositories and deploy on push. All or none; needs `YACHT_BASE_URL`. The key is the PEM GitHub generates, inline (newlines may be `\n`) or as a file path |
| `YACHT_DEBUG` | `false` | Verbose logging |

The full list, with the reasoning behind each, is in
[`.env.example`](.env.example).

## Wrapping the engine

Yacht is an engine with four seams — orchestrator, identity, dashboard chrome,
notifications — and package [`engine`](engine) is its public surface. An
application built on it composes the same engine with overrides rather than a
fork:

```go
cfg, _ := engine.LoadConfig()
engine.Run(ctx, cfg, engine.Overrides{
	Slots:    myChrome{},              // brand, header tools, banner, extra nav
	Identity: myOrganisations,         // who a request acts as
	Extra:    engine.ExtraRoutes{Owner: mountBilling},
})
```

Everything commercial belongs in the wrapper: `make verify` refuses a tenant,
subscription, invoice or wallet declared in the engine.

Two things in the chrome are worth knowing. `Slots.BrandMark` replaces Yacht's
mark beside your `BrandName` (`templ.NopComponent` for a wordmark alone);
`Slots.BrandBadge` draws a word beside the name as a small outlined chip, such
as a release stage, and `Slots.ProductNote` is a line said where the dashboard
introduces the product: under the signed-out card and on a new team's empty
projects page. The mail has the same pair: `Overrides.MailBrand` is the name
the footer signs with, and `Overrides.MailIntro` a paragraph at the end of the
mails that introduce the product (`Message.Introduces`), and the CLI takes a
`Stage` after its version (`-X main.stage=…`). And
while an operator is acting as a team, the engine draws its acting notice above
whatever `Slots.Banner` you set — it composes with your banner and cannot be
replaced by it. `Surfaces.ActingAs` says whether a request is acting, for
deciding what else to show. A wrapper that builds its own identity on
`Accounts.Provider` passes `engine.OperatorCheck(cfg.Operators)` to
`WithActingCheck` to keep impersonation; without it, no session acts as
anything.

Sleeping is driven through `Engine.Apps` like quotas are:
`SetTeamSleepDefault(ctx, team, engine.SleepPolicy{Enabled: true, After: 30 * time.Minute})`
turns it on for a plan's teams, `SetSleepSetting` and `SleepStatus` override
and read one app, and `SleepNow` / `Wake` do it by hand. For metering, an app
asleep has `App.RunningReplicas()` of zero, and
`SleepIntervals(ctx, team, from, to)` with `engine.AwakeWithin` says how long
each app was awake in a window — charge replicas × awake time. `Serve` runs
the waker beside the dashboard; a wrapper serving its own handler serves
`Engine.Waker()` on `Config.WakerListenAddr()` too, and
`Overrides.WakerBrand` names it on the waking-up page.

Regions are on `Engine.Apps` too: `Regions` and `Region` list them with their
machines and apps, `SetRegion(ctx, engine.Region{…})` configures one,
`AppRegion` says where an app lives, `MoveApp` moves one, and
`CreateInput.Region` and `DeployTemplateIn` place new apps. For DNS,
`Engine.Routes(ctx)` is every hostname with its region and edge, and
`Overrides.Routes` takes an `engine.RouteObserver` told when they change.

To delete an app's stored data and keep the app — its settings, variables,
domains, history and the volume's own definition —
`Engine.Apps.EraseVolume(ctx, team, app, volume)` deletes the claim behind one
of its volumes; with reclaim policy `Delete`, the storage class then deletes
the data. The engine can see that the claim is gone, not that the data is:
local-path storage whose node is down, a statically provisioned volume, or NFS
with `archiveOnDelete` can keep it, whatever the claim says. A claim whose
volume is `Retain` is refused with `engine.ErrVolumeRetained`, since deleting
it would erase nothing.

The app must be stopped: scaled to zero, running a release of zero — a scale to
zero whose deploy failed is not stopped — not asleep, with no deploy in flight;
and nothing in the cluster may mount the claim or start something that would:
a pod short of finished (pending, running, terminating, a Job's retry), the
app's Deployment at any replicas, its CronJob unless suspended, a Job not yet
finished. Otherwise it is refused with `engine.ErrVolumeInUse`. A pod that
starts between the check and the delete leaves the claim Terminating until it
ends, and the call says so. The check and the delete happen under the app's
convergence lock; the wait for the claim to go (up to a minute; call again to
keep waiting) does not, so one slow claim holds up no other app.

A stopped app is given no new claim, and a claim still being deleted is not
mounted — a start meets it as `ErrVolumeDeleting`, to try again — so the next
start gets a new, empty one, at the same size and path. Erasing a volume
already erased does nothing. A volume detached with `DeleteVolume`, whose claim
was kept, can be erased by its name. `backups` is the claim a database's
backups are kept on, and no volume's name: it is refused for a new volume, and
by `EraseVolume`. Each erase is logged at warn before the claim is deleted —
with the claim's uid and the persistent volume behind it — and again with the
outcome; a refusal, or nothing to erase, at info.

A database is a workload with a data volume like any other: its next start
initialises an empty database with the credentials it had, so what refers to
it connects to nothing. Its backups are elsewhere and are not erased —
`Backups` and `DeleteBackup` are for those. Not on the dashboard or the API:
there is no undo.

To keep some deploys from happening, `Overrides.Admit` is asked before the
engine admits each one — before anything is written for it, and with no lock
held:

```go
engine.Overrides{
	Admit: func(ctx context.Context, r engine.AdmitRequest) error {
		if r.ActorKind == "system" {
			return nil // the wrapper's own calls, made on engine.WithSystemActor(ctx)
		}
		if held(ctx, r.OwnerID) {
			return &engine.AdmitRefusal{Message: "Deploys are paused for this team."}
		}
		return nil
	},
}
```

`AdmitRequest` names the owner; the app (`AppID` is `uuid.Nil` for one the
deploy creates, and `App` the name it will have); its project, environment and
region; `Replicas` the deploy runs and `CurrentReplicas` the app runs now; who
asked — `ActorKind` `user`, `token`, `webhook` or `system`, and `ActorID`, the
person's or the token's id when there is one; and what asked, as `Trigger`:

- `AdmitCreate`: a new service, from the dashboard, a repository, a database,
  or a template's stack, each app of which is asked about before any exists.
- `AdmitRedeploy`, `AdmitRollback`, `AdmitUpload` (the CLI's `up`) and
  `AdmitStaged` (deploying the changes an app has waiting).
- `AdmitUpdate`: a change that rolls out when it is saved — settings, a health
  check, a database update, and a variable: set, removed, or a `.env` edit.
- `AdmitScale`: a new replica count. A scale to zero stops the app and is never
  asked, nor is a count the app already runs. A scale runs the release the app
  is running at the new count and nothing else: changes staged for the app
  stay staged until they are deployed.
- `AdmitVolume` (storage attached or grown) and `AdmitMove` (a move to the
  region `Region` names).
- `AdmitPush` (an app's own webhook) and `AdmitGitHubPush`. A push that has to
  wait behind a deploy in flight is asked about when it arrives and again, as
  `AdmitQueuedPush`, when the engine's own loop admits it.
- `AdmitEnvironment` and `AdmitPullRequest`: each service copied into a new
  environment, asked about before the environment is made.

An `*engine.AdmitRefusal` is shown as it is — a plain sentence when its
`Message` is empty: on the dashboard, as the API's `refused` error (403),
and as `Ignored — <message>` beside a Git host's delivery and as the app's
last delivery. A refused queued push is dropped, not tried again. A GitHub push
that reaches several teams is refused only for those refused.

Any other error, or no answer within `engine.AdmitTimeout` (5 seconds), fails
the deploy with `engine.ErrAdmissionUnavailable` — "deploys can't be checked
right now" — and the error itself goes only to the log, since it may name the
wrapper's own systems. The API answers it 503. A push it happens to is
recorded on the app as one that could not be checked, and its delivery fails
so it can be sent again; a GitHub delivery sent again reaches only the apps
that could not be checked, not those that took it the first time. A queued push it happens to stays queued,
and the engine waits longer each time before asking about it again.

Each path asks before its transaction, so a slow hook holds up only the
deploy it is asked about. Two places also ask as a fallback, for a path added
later that forgets to: where a deployment row is written, and a new app's
first deploy. None of the paths above reaches them unasked; if one did, the
hook would run inside that transaction, holding the app's row and, for a new
app, its owner's quota row and the install's capacity policy row — so it
should never call back into `Engine.Apps`.

Not asked: a secret variable set or removed, which the running release does
not hold and the next deploy reads; an empty service, which deploys nothing
until its first upload, and a bucket, which never deploys; waking a sleeping
app, which runs the release already admitted (stop an app by scaling it to
zero); and the engine finishing a deploy it already admitted, after a restart,
or converging an app on what it was already admitted with.

For charging egress, `Engine.Egress(ctx, from, to)` is the bytes each app sent
to the internet in the window — the response bodies the ingress served for it
and for its waker while it slept, from Traefik's counters read raw, summed over
its replicas — one `engine.EgressUsage` per app with its team, project and app
ID, including an app deleted during or after the window. Windows that meet
neither overlap nor leave a gap, a counter restarting or coming back after a
sleep counts from zero, a gap of up to a day in the store's scraping loses
nothing, and reading a window again gives the same answer. It needs the
metrics store, scraping Traefik and keeping the scraper's `up` series: without
one it returns `engine.ErrEgressUnmeasured`; a window that ended less than a
minute ago, `engine.ErrEgressWindowOpen`; and a store it cannot read, an error
rather than zero. Not counted: traffic between apps, the platform's own, what
an app sends out on its own account, TCP proxies, and buckets, whose downloads
share one S3 address that nothing counts per bucket.

## Security posture

Workloads are hardened by construction, not by configuration. Every namespace
Yacht creates is labelled for Pod Security Admission at `restricted` and gets a
default `LimitRange`; every pod runs with:

- `runAsNonRoot`, `allowPrivilegeEscalation: false`, `privileged: false`
- all Linux capabilities dropped
- `seccompProfile: RuntimeDefault`
- a read-only root filesystem, with a writable `/tmp` so that stays practical
- no service account token mounted

There is no API for privileged containers, host networking, or host paths —
not as an omission to be filled in later, but because a request for them has
nowhere to go. Images that genuinely need a writable root filesystem have one
explicit, visible escape hatch (`WritableRootFilesystem`).

An important consequence: **images that run as root will not start.** That is
the intended behaviour. Most official images already ship a non-root user.

### Builds and the registry credential

One registry account holds every team's images, so no part of a build that
runs a team's code can reach its credential. A Dockerfile is built with no
credential at all, into an OCI image layout; the engine then reads that layout
out of the build, checks every blob against its digest, and pushes it itself,
running nothing from the image. A buildpacks build runs the lifecycle a phase
a container, and only the phases that run none of the repository's code —
analyze and export — have the credential.

Two consequences a team can notice:

- **A Dockerfile's `FROM` is pulled anonymously, including from this
  install's own registry.** A Dockerfile used to pull with the install's
  credential; it no longer has it. A `FROM` naming an image in the install's
  private registry — another app's image, say — now fails unless that image
  can be pulled without credentials. Use a public base image, or one from a
  registry the Dockerfile can reach without Yacht's account.
- **Some variable names are not given to buildpacks.** `PATH`, `ENV`,
  `BASH_ENV`, `IFS`, `PS4`, `SHELLOPTS`, `BASHOPTS`, `CDPATH`, `GLOBIGNORE`,
  `GCONV_PATH`, `GLIBC_TUNABLES`, `LOCPATH`, `NLSPATH`, `HOSTALIASES`,
  `RESOLV_HOST_CONF`, and anything starting `LD_`, `DYLD_`, `CNB_`,
  `BASH_FUNC_` or `MALLOC_` change how programs load or shells start, and a
  buildpacks build leaves them out of the buildpacks' environment and says so
  in the build log. They still reach the running app, and a Dockerfile still
  gets any it declares with `ARG`.

### Network isolation

Every app's namespace also gets a `NetworkPolicy`. It accepts connections
from the same project's apps and from the platform — the ingress controller,
the engine's waker, anything in a namespace Yacht did not make for a team —
and refuses them from other projects' apps, every other team's, and builds,
which run customers' Dockerfiles. Nothing connects to a build at all. One
exception keeps references working: an app in another of the team's projects
whose variables name this one (`${{db.DATABASE_URL}}`, or its full host) is
let in too.

`YACHT_NETWORK_ISOLATION=strict` limits the way out as well, and is what a new
install is given. Apps, and the jobs that back up and restore their databases,
reach:

- DNS: the cluster's resolver in `kube-system`, port 53 over UDP and TCP;
- their own team's apps, databases included, in any of its projects (the
  receiving end still admits only its project and the peers above);
- public addresses: Git hosts, package mirrors, image and package registries,
  mail relays, external buckets and APIs;
- the ingress controller's HTTP and HTTPS entrypoints, and K3s's load
  balancer in front of them, as the internet does. A request for one of the
  cluster's own public addresses arrives there by a private one, so without
  this an app could not call another app's URL, nor reach a bucket or
  registry the cluster serves under a domain;
- ranges named in `YACHT_EGRESS_ALLOW`.

Builds reach the same, except any team's apps. Nothing else private is
reachable: not cloud metadata (`169.254.169.254`), not the nodes' private
addresses, so not the kubelet, the Kubernetes API, the engine or a Postgres
listening there, not a Garage admin API on a private address, not anything
else on the LAN. A node's public address is a public address, and is
reachable as it is from the internet: firewall what listens on it. The way in
is the same under both modes, so the ingress controller and the waker reach
apps as before.

`team` is what an unset `YACHT_NETWORK_ISOLATION` means. That keeps an
install made before strict was the default — whose settings have no line for
it — on what it has always run on: the installer writes strict only on a
machine with no `/etc/yacht/yacht.env` yet, a re-run writes `team` into a file
without the line, and `upgrade.sh` never touches the file. `off` writes no
policy at all. Namespaces made before a change of mode are brought into line
at startup.

#### Moving an existing install to strict

Under `team`, any app or build — and a build runs whatever a repository's
Dockerfile says — can reach the cloud provider's metadata service (on most
clouds, the machine's credentials), the kubelet and the Kubernetes API on the
nodes' addresses, the engine's own port and waker, and every private address
the machine can, including a Postgres or a Garage admin API listening on one.
Isolation between teams then rests on those all refusing a stranger.
`upgrade.sh` says so after each upgrade until the install is strict.

Before switching, check what the install's apps and builds reach on a
private address, because strict refuses each of them:

- an image registry on the LAN, or one the cluster serves by its Service
  address rather than through the ingress — builds stop pushing;
- a backup bucket (`YACHT_BACKUP_S3_ENDPOINT`) or a Garage endpoint
  (`YACHT_BUCKETS_ENDPOINT`) on a private address — backups and apps stop
  reaching it;
- a `YACHT_BASE_URL` or `YACHT_BUILD_SOURCE_URL` that is a private address,
  not the ingress — `yacht up` builds stop fetching their source;
- anything else an app talks to on the LAN, or another team's TCP proxy
  reached through the cluster's own address — the connection arrives at the
  other team's pod, which strict keeps apps from dialling;
- IPv6 destinations, on a dual-stack cluster: strict lets out IPv4 only.

Name the first three in `YACHT_EGRESS_ALLOW` as narrowly as possible, a /32
each. A range that holds the nodes or the Postgres hands that back to every
app. Then set `YACHT_NETWORK_ISOLATION=strict` in `/etc/yacht/yacht.env`
(adding the line if it is not there) and restart:

```bash
sudoedit /etc/yacht/yacht.env    # YACHT_NETWORK_ISOLATION=strict
sudo systemctl restart yacht
```

Every namespace's policy is rewritten as the engine starts; the log says
`network isolation in place mode=strict`. Run one build and check one app
still reaches its database and the internet; setting `team` again and
restarting undoes it the same way. Re-running the installer keeps the value.

A wrapping application can change the mode while the engine runs, with
`Engine.SetNetworkIsolation`: every namespace is rewritten before it
returns, and a deploy racing the change never leaves one on the old mode.
The settings are then only where it starts. With several replicas, the
wrapper keeps the setting where each replica reads it, and calls this on
every replica.

This needs a network plugin that enforces NetworkPolicy. K3s's does, through
its embedded policy controller; flannel alone does not.

### What the engine reaches for you

Some of what a team types makes the engine itself open a connection: an image
reference is resolved to a digest at its registry, a repository URL is asked
for its branches, a webhook is sent. The engine sits inside the cluster, where
it can reach what no team can — the Kubernetes API, every Service, the cloud's
metadata endpoint — so those connections go to public addresses only.
Loopback, the private and carrier-grade-NAT ranges, link-local, IPv6 unique
local and site-local addresses, the documentation and reserved ranges, and
the IPv6 forms that carry an IPv4 address inside them (NAT64, 6to4, Teredo,
IPv4-translated) are refused, checked on the address actually dialled, for
every redirect hop.

The install's own registry, as configured under **Admin → Registry**, is always
reached, for references that name it. Anything else private that apps
legitimately use — a registry on the LAN or a tailnet — is named in
`YACHT_OUTBOUND_ALLOW`. Prefer `host:port`, such as `registry.lan:5000` or
`10.0.0.20:5000`: it opens the one service, where a bare host or a range opens
every port there to anything a team types. An address or range allowed is
still refused where `YACHT_OUTBOUND_DENY` covers it; a host named is reached
however it resolves. Ranges the cluster uses that are not private by address
go in `YACHT_OUTBOUND_DENY`.

One place is weaker than the dial check, because the dial is not the engine's
to check: through an HTTP proxy (`HTTPS_PROXY`), the destination's name is
resolved and checked before the request is handed to the proxy, and a name
that answers differently a moment later gets past it. An `ssh://`
repository's branches are not listed at all, and nothing is dialled for one:
the engine has no key to list with.

### Private networking

Inside a project and environment, a service reaches another by its name, as
on Railway: `db`, or `db.internal`. Each app's namespace is given an alias for
every other service of its project and environment, a Service of type
`ExternalName` answering with the sibling's full name, so the name resolves
nowhere else. Plain `db` needs nothing more. `db.internal` needs one rule in
the cluster's CoreDNS, `orchestrator.PrivateDNSRewrite`; on K3s, put it in the
`coredns-custom` ConfigMap in `kube-system` under a key ending `.override`,
and CoreDNS loads it within about a minute and a half. The engine keeps the
aliases in line every ten seconds. Settings › Networking shows the name.

### Signing in

An emailed link is how everybody gets in first, and it never stops working. A
password is optional and additive: it is added from **Account**, and from then
on either one opens the same session.

- Stored only as an Argon2id hash with a per-row random salt, with the cost
  parameters inside the stored string — so raising them later re-hashes people
  as they sign in rather than resetting anybody.
- A minimum of 12 characters and no composition rules. Every such rule is a
  constraint an attacker subtracts from the search space, and in practice they
  produce a shorter password with a digit on the end.
- Sign-in never reveals whether an address is registered or whether it has a
  password. An unknown address, an address with no password, and a wrong
  password produce the same message, the same status and the same cost.
- Five attempts per address and twenty per client every fifteen minutes,
  counted separately from the link's own budget — so guessing at somebody's
  password can never lock them out of the link they rely on. There is **no
  account lockout**: on a known address that is a denial of service, and the
  most valuable address on any install is the one in the operator's `.env`.
- Adding, changing or removing a password needs either the current password or
  a sign-in from the last ten minutes. Changing or removing one signs out every
  other browser; adding a first one signs out nothing.
- Removing it is allowed, because the emailed link never stopped working.

**Forgotten it?** Ask for a sign-in link, follow it, and set a new one from
Account. There is no separate reset link, deliberately: a magic link already
goes to the same mailbox and grants strictly more, so a second kind of token
would add a table, four routes and four more expiry rules without adding any
security.

No password is ever logged, and none is rendered back into a page.

## Architecture

Yacht is built to be wrapped. Anything that needs to differ for a hosted,
multi-tenant deployment goes through one of three seams, so a larger
application can build on this module rather than fork it:

| Seam | Interface | Engine ships | A wrapper supplies |
|---|---|---|---|
| Orchestration | `orchestrator.Orchestrator` | single cluster | multi-cluster placement |
| Identity | `identity.Provider` | single owner, bearer token | tokens resolved to an account |
| Dashboard chrome | `web.SlotProvider` | plain navigation | account switcher, usage, billing |

Two rules keep the seams honest:

1. **No Kubernetes types cross the orchestrator boundary.** Callers never
   import `client-go`, and a non-Kubernetes backend stays possible.
2. **Every table carries `owner_id`, and unique constraints are scoped by it.**
   The engine writes one value there forever. It exists so that scoping is a
   cheap indexed predicate rather than a join added later — a predicate is a
   check that gets written, a join is a check that gets skipped.

```
cmd/yacht             entrypoint and wiring
internal/app          workload lifecycle — keeps database and cluster agreeing
internal/account      people: users, teams, roles, invitations
internal/cluster      how a machine joins this cluster
internal/config       environment configuration
internal/domain       hostnames — the one we issue, and the ones people bring
internal/notify       delivers messages to people
internal/registry     external image-registry settings and credentials
internal/secret       values that must survive a database dump
internal/identity     SEAM 2 — who owns this request
internal/orchestrator SEAM 1 — the runtime contract
          └── k8s     Kubernetes implementation
internal/store        schema, embedded migrations, sqlc queries
internal/web          SEAM 3 — dashboard, slot-based layout
```

The database is the source of truth for which apps exist; the cluster is the
source of truth for how they are doing. Neither is asked the other's question,
which is why listing apps never enumerates Deployments and why status is never
cached in a column that can go stale.

## Development

```bash
make assets     # templ codegen + Tailwind
make check      # vet + database-backed race tests
make verify     # every local CI/release gate, including the gallery
make build
make dev        # rebuild and run
```

`make check` requires `YACHT_TEST_DATABASE_URL` so owner-scoping and other
database security tests cannot silently skip. For an intentionally partial run,
opt out explicitly with `YACHT_ALLOW_DATABASE_TEST_SKIPS=1 make check`.

`templ` and `sqlc` are Go tool dependencies, and `make css` downloads the
**Tailwind standalone CLI** — a single binary, no Node or npm. A full
`make verify` also requires PostgreSQL, `YACHT_TEST_DATABASE_URL`, and
`shellcheck`.

Generated `*_templ.go` files and the compiled `app.css` are both committed,
which keeps plain `go build` working for anyone who has not run codegen. CI
rebuilds both and fails on drift.

### Design system

The UI uses the [templUI](https://templui.io) / shadcn token set — the same
CSS custom properties, so a component copied in with `templui add <name>`
inherits this theme unchanged. Deliberate departures:

- **Monochrome primary.** A saturated primary button reads as consumer
  software. Colour is reserved for state, where it carries information.
- **Pure neutral greys and Inter.** Chroma-zero greys, so the only colour on a
  page means something, and Inter bundled in the binary (no font CDN), with
  tabular figures wherever numbers line up.
- **Cards on a canvas.** The content column sits on a soft canvas; panels,
  tables and forms are white `rounded-xl` cards with a hairline and no shadow.
  Controls and nav rows are `rounded-lg`, at 8px radius.
- **Denser than stock where it counts.** 14px prose and controls, 13px table
  rows, h-8 controls, and a square readout strip (`.metrics`) instead of a
  grid of stat cards.
- **Status is a dot and a word in a soft pill of its own colour**, tinted from
  `currentColor` so a tone means the same as text, dot and fill.
- **Shared page parts.** `.page-head` / `.page-title` / `.page-sub`, `.panel`,
  `.form-row`, and the list `.toolbar`, `.filters` and `.pager` are classes
  rather than templates, so an application wrapping the engine draws its own
  pages with the same parts.

Light and dark both ship, resolved before first paint so there is no flash on
navigation.

### Visual states

Every state the dashboard can be in — degraded workloads, failed deploys, a
node at 98%, an unreachable cluster — renders from a gallery, without needing a
cluster or a database:

```bash
YACHT_GALLERY_OUT=/tmp/gallery go test ./internal/web -run Gallery
```

Those are the states that silently rot, because nobody sees them until a
customer does. The generated gallery can be reviewed directly from its output
directory.

Tests use the `client-go` fake clientset, so the full orchestration path —
namespaces, security context, apply idempotency, status — is verified without
a cluster.

## Contributing

Issues and pull requests are welcome. There is no CLA; contributions are
licensed under MIT, the same as the project.

[CONTRIBUTING.md](CONTRIBUTING.md) covers getting set up, what CI enforces, and
the conventions this codebase holds to. One thing worth knowing before your
first test run: database-backed tests skip themselves without a DSN, so
`make check` refuses to start until `YACHT_TEST_DATABASE_URL` is set or you
explicitly opt in to a partial run.

Found a vulnerability? Please do not open an issue — see
[SECURITY.md](SECURITY.md). Participation is covered by the
[Code of Conduct](CODE_OF_CONDUCT.md).

## License

MIT — see [LICENSE](LICENSE).
