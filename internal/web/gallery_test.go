package web

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/google/uuid"

	"github.com/codeblocktz/yacht/internal/account"
	"github.com/codeblocktz/yacht/internal/app"
	"github.com/codeblocktz/yacht/internal/cluster"
	"github.com/codeblocktz/yacht/internal/domain"
	"github.com/codeblocktz/yacht/internal/orchestrator"
)

// A gallery of every visual state the dashboard can be in.
//
// Two jobs. It renders documentation images without needing a cluster or a
// database, and it is the scaffolding for visual regression: the states that
// are hardest to reach by clicking — a degraded workload, a failed deploy, a
// node at 95% — are exactly the ones that silently rot, because nobody sees
// them until a customer does.
//
// Writes files only when YACHT_GALLERY_OUT is set, so the normal test run stays
// a normal test run:
//
//	YACHT_GALLERY_OUT=/tmp/gallery go test ./internal/web -run Gallery
func TestGallery(t *testing.T) {
	out := os.Getenv("YACHT_GALLERY_OUT")
	if out == "" {
		t.Skip("set YACHT_GALLERY_OUT to write gallery HTML")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	writeGalleryAssets(t, out)
	writeGallerySearchIndex(t, out)

	pages := append(galleryPages(), chromeGalleryPages()...)
	pages = append(pages, githubGalleryPages()...)
	pages = append(pages, databaseGalleryPages()...)
	pages = append(pages, bucketGalleryPages()...)
	pages = append(pages, observeGalleryPages()...)
	for _, g := range append(pages, regionGalleryPages()...) {
		path := filepath.Join(out, g.file)
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		if g.standalone {
			if err := g.page.Render(context.Background(), f); err != nil {
				f.Close()
				t.Fatalf("render %s: %v", g.file, err)
			}
			f.Close()
			t.Logf("wrote %s", path)
			continue
		}
		// Drawn as the operator sees it, on an install with every optional
		// page: the gallery is for reviewing every page, and the Admin group
		// is part of the chrome. Signed in, in a team, with projects — the
		// sidebar a real install draws, rather than an empty one.
		opCtx := galleryChromeContext(context.WithValue(context.Background(), surfacesKey{},
			Surfaces{Operator: !g.customer, Quotas: true, Regions: true, DNS: true, Registry: true,
				ActingAs: g.actingAs}), g)
		slots := DefaultSlots{}.Slots(opCtx,
			httptest.NewRequest("GET", g.path, nil))
		slots.Breadcrumb = g.crumbs
		slots.Bare = g.bare
		// Composed the way the server's render does it, so the alert is
		// reviewed where it ships: under the acting notice, above the rest.
		slots.Banner = withCapacityBanner(g.banner, slots.Banner)
		// No gallery page is the canvas. Under /apps/ the live app draws its
		// panel on one, which brings its own inset; the gallery draws the panel's
		// contents alone, and in the full-bleed shape they sat flush against the
		// sidebar with nothing to scroll them.
		slots.FullBleed = false
		if g.bare {
			slots.Nav = nil
			slots.SidebarTop = nil
			slots.SidebarFooter = nil
		}
		// Rendered with the same surfaces the slots were built from: the layout
		// reads one of them itself — the acting notice — so a page drawn
		// against an empty context would review a chrome that never ships.
		if err := Layout(slots, g.page).Render(opCtx, f); err != nil {
			f.Close()
			t.Fatalf("render %s: %v", g.file, err)
		}
		// A state only a person can put the page in — a menu open, the rail
		// collapsed — is put there by a script after the page's own have run.
		if g.boot != "" {
			fmt.Fprintf(f, "<script>window.addEventListener(\"load\", function () {"+
				" setTimeout(function () { %s }, 60); });</script>\n", g.boot)
		}
		f.Close()
		t.Logf("wrote %s", path)
	}
}

// writeGalleryAssets copies the embedded assets next to the rendered HTML.
//
// The pages ask for /assets/css/app.css, and nothing answers that when the
// output is opened on its own. Without this the gallery renders unstyled, which
// is worse than not rendering at all: an unstyled page still looks like a page,
// so the states this exists to check are missing without anything saying so.
//
// Written from the same embedded FS the server serves, so what is reviewed here
// is what ships rather than whatever happens to be in the working tree.
func writeGalleryAssets(t *testing.T, out string) {
	t.Helper()

	count := 0
	err := fs.WalkDir(assetsFS, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := assetsFS.ReadFile(p)
		if err != nil {
			return err
		}
		// p is already "assets/...", so joining it onto out reproduces the
		// layout the /assets URLs expect when out is the document root.
		dst := filepath.Join(out, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		count++
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		t.Fatalf("write gallery assets: %v", err)
	}
	t.Logf("wrote %d assets", count)
}

type galleryPage struct {
	file   string
	path   string
	crumbs []Crumb
	page   templ.Component

	// bare renders the page the way renderSignedOut does: no sidebar, no top
	// bar. Without it the signed-out pages are reviewed wearing chrome they do
	// not ship with, which is the opposite of what a gallery is for.
	bare bool

	// actingAs draws the page as an operator acting as this team sees it.
	actingAs string

	// boot is script run once the page has loaded, to put the chrome in a
	// state only interaction reaches: the rail, an open menu, the palette.
	boot string

	// solo draws the chrome of an install with no accounts: one owner, no
	// teams to switch between.
	solo bool

	// banner is the operator's capacity alert, drawn as the server would.
	banner templ.Component

	// customer draws the page as somebody who does not run the install.
	customer bool

	// standalone is a page that is its own document — the waker's — and is
	// written as it is served, with no layout around it.
	standalone bool
}

// section renders a labelled band so several states can share one image.
func section(title, note string, body templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		fmt.Fprintf(w, `<div class="mb-8"><div class="mb-2 flex items-baseline gap-3">`+
			`<span class="micro">%s</span>`+
			`<span class="text-[11.5px] text-muted-foreground">%s</span></div>`,
			templ.EscapeString(title), templ.EscapeString(note))
		if err := body.Render(ctx, w); err != nil {
			return err
		}
		_, err := w.Write([]byte(`</div>`))
		return err
	})
}

func stack(parts ...templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		for _, p := range parts {
			if err := p.Render(ctx, w); err != nil {
				return err
			}
		}
		return nil
	})
}

func galleryPages() []galleryPage {
	now := time.Now()

	mk := func(name, image string, replicas, ready int32, phase orchestrator.Phase,
		known bool, msg string) app.App {
		return app.App{
			ID: uuid.New(), OwnerID: "owner-local", Name: name,
			Namespace: app.Namespace("owner-local", name),
			Image:     image, Replicas: replicas, Port: 8080,
			Variables: varsFrom(map[string]string{"LOG_LEVEL": "info", "NODE_ENV": "production"}),
			CreatedAt: now.Add(-72 * time.Hour), UpdatedAt: now.Add(-11 * time.Minute),
			StatusKnown: known,
			Status: orchestrator.AppStatus{
				Phase: phase, Desired: replicas, Ready: ready,
				Available: ready, Message: msg,
			},
		}
	}

	running := mk("web", "nginx:alpine", 2, 2, orchestrator.PhaseRunning, true, "")
	degraded := mk("api", "ghcr.io/codeblocktz/api:v2.4.1", 3, 1,
		orchestrator.PhaseDegraded, true, "1/3 replicas ready")
	pending := mk("worker", "ghcr.io/codeblocktz/worker:v1", 2, 0,
		orchestrator.PhasePending, true, "")
	stopped := mk("batch", "ghcr.io/codeblocktz/batch:v3", 0, 0,
		orchestrator.PhaseStopped, true, "")
	unknown := mk("cache", "valkey/valkey:8-alpine", 1, 0, "", false, "")
	failing := mk("mailer", "ghcr.io/codeblocktz/mailer:v9", 1, 0,
		orchestrator.PhasePending, true,
		`Back-off pulling image "ghcr.io/codeblocktz/mailer:v9": ErrImagePull`)

	// Hostnames on some apps and not others, over both schemes: an install
	// without wildcard TLS is a state that must look right too.
	running.Host, running.TLS = "web.apps.example.com", true
	degraded.Host = "api.apps.example.com"

	allApps := []app.App{running, degraded, pending, stopped, unknown, failing}

	// An app built from a repository, with limits set. The settings tab reads
	// quite differently for one of these — the image is not its own to change.
	gitApp := mk("api", "yacht-reg:5000/owner-local-api:d0ed801", 1, 1,
		orchestrator.PhaseRunning, true, "")
	gitApp.Source = app.SourceGit
	gitApp.Repo = app.Repo{
		URL: "https://github.com/codeblocktz/example-api", Branch: "main", Subdir: "server",
	}
	gitApp.CPULimit, gitApp.MemoryLimit = "1", "1Gi"
	gitApp.CPURequest, gitApp.MemoryRequest = "250m", "256Mi"

	pods := []orchestrator.PodInfo{
		{Name: "web-7d9f4b6c85-2xk9p", Namespace: "yacht-a1b2", Phase: "Running",
			Node: "yacht-cp", Ready: 1, Total: 1, CreatedAt: now.Add(-4 * time.Hour)},
		{Name: "api-5c8b7d94f6-hq2mz", Namespace: "yacht-c3d4", Phase: "Running",
			Node: "yacht-w1", Ready: 1, Total: 2, Restarts: 4, CreatedAt: now.Add(-time.Hour)},
		{Name: "worker-64b9c7f8d2-pl4vn", Namespace: "yacht-e5f6", Phase: "Pending",
			Node: "", Ready: 0, Total: 1, CreatedAt: now.Add(-90 * time.Second)},
		{Name: "mailer-8f7d6c5b4a-zz91k", Namespace: "yacht-0718", Phase: "Failed",
			Node: "yacht-w1", Ready: 0, Total: 1, Restarts: 12, CreatedAt: now.Add(-20 * time.Minute)},
	}

	nodes := []orchestrator.NodeInfo{
		{
			Name: "yacht-cp", Ready: true, Roles: []string{"control-plane", "master"},
			Address: "10.0.0.4", Version: "v1.36.2+k3s1", OS: "linux", Architecture: "arm64",
			CPUCapacityMillis: 4000, CPUUsedMillis: 760,
			MemCapacityBytes: 8 << 30, MemUsedBytes: 3<<30 + 512<<20,
			Pods: 23, PodCapacity: 110, UsageKnown: true, Pool: "system",
		},
		{
			Name: "yacht-w1", Ready: true, Roles: []string{"worker"},
			Address: "10.0.0.5", Version: "v1.36.2+k3s1", OS: "linux", Architecture: "arm64",
			CPUCapacityMillis: 2000, CPUUsedMillis: 1640,
			MemCapacityBytes: 4 << 30, MemUsedBytes: 3<<30 + 300<<20,
			Pods: 31, PodCapacity: 110, UsageKnown: true, Pool: "apps",
		},
		{
			Name: "yacht-w2", Ready: false, Roles: []string{"worker"},
			Address: "10.0.0.6", Version: "v1.36.2+k3s1", OS: "linux", Architecture: "amd64",
			CPUCapacityMillis: 2000, CPUUsedMillis: 1960,
			MemCapacityBytes: 4 << 30, MemUsedBytes: 3<<30 + 900<<20,
			Pods: 8, PodCapacity: 110, UsageKnown: true, Unschedulable: true,
		},
	}

	summary := orchestrator.ClusterSummary{
		Nodes: 3, NodesReady: 2, Pods: 62, PodCapacity: 330,
		CPUUsedMillis: 4360, CPUCapacityMillis: 8000,
		MemUsedBytes: 10<<30 + 700<<20, MemCapacityBytes: 16 << 30,
		Volumes: 13, UsageKnown: true,
	}

	// Each with a release, so the history shows which rows can be rolled back
	// to: the succeeded one can; the failed and cancelled ones never ran.
	release := func() *uuid.UUID { id := uuid.New(); return &id }
	deployments := []app.Deployment{
		{ID: uuid.New(), ReleaseID: release(), Image: "nginx:alpine", Revision: "initial", Status: "running",
			StartedAt: now.Add(-12 * time.Minute)},
		{ID: uuid.New(), ReleaseID: release(), Image: "nginx:1.27", Revision: "redeploy", Status: "succeeded",
			StartedAt: now.Add(-6 * 24 * time.Hour)},
		{ID: uuid.New(), ReleaseID: release(), Image: "nginx:1.26", Revision: "scale:4", Status: "failed",
			Message: "readiness probe never passed", StartedAt: now.Add(-7 * 24 * time.Hour)},
		{ID: uuid.New(), ReleaseID: release(), Image: "nginx:1.25", Revision: "redeploy", Status: "cancelled",
			StartedAt: now.Add(-21 * 24 * time.Hour)},
	}

	return []galleryPage{
		{
			file: "states-apps.html", path: "/apps",
			crumbs: []Crumb{{Label: "Apps"}},
			page: stack(
				section("App states", "running · degraded · pending · stopped · unknown · image pull failure",
					panelWrap(appRows(allApps))),
				section("Empty state", "no workloads yet", panelWrap(emptyApps(""))),
				section("Cluster unreachable", "records still render; live status does not",
					clusterCallout(`Get "https://10.0.0.4:6443/version": dial tcp: i/o timeout`)),
			),
		},
		{
			file: "states-detail.html", path: "/apps/web",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "web"}},
			page: AppDetail(AppDetailData{
				App: running, Siblings: allApps, Tab: "",
				Pods: pods[:2], Deployments: deployments,
			}),
		},
		{
			// Settled, so the history offers rollback: the earlier release that
			// ran can be gone back to, and the failed and cancelled ones cannot.
			file: "states-detail-history.html", path: "/apps/web",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "web"}},
			page: func() templ.Component {
				settled := append([]app.Deployment{{
					ID: uuid.New(), ReleaseID: release(), Image: "nginx:1.28", Revision: "redeploy",
					Status: "succeeded", IsActive: true, StartedAt: now.Add(-40 * time.Minute),
				}}, deployments[1:]...)
				a := running
				a.ActiveReleaseID = settled[0].ReleaseID
				return AppDetail(AppDetailData{
					App: a, Siblings: allApps, Pods: pods[:2], Deployments: settled,
				})
			}(),
		},
		{
			file: "states-detail-degraded.html", path: "/apps/api",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "api"}},
			page: AppDetail(AppDetailData{
				App: degraded, Siblings: allApps, Tab: "metrics", Pods: pods[1:3],
				Deployments: deployments[2:],
			}),
		},
		{
			// The HTTP logs tab, which since request logging became a default
			// has three states and no buttons.
			//
			// The two empty ones are why this page exists. Reaching them by
			// clicking means either catching the seconds while the ingress
			// controller restarts, or building a cluster whose controller k3s
			// did not install — so they are seen once, on the day they are
			// written, and never again.
			file: "states-http-logs.html",
			path: "/apps/web/deployments/x/logs?view=http",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "web"},
				{Label: "HTTP logs"}},
			page: stack(
				section("Requests recorded", "the timeline is coloured by status class, and is not paged with the rows",
					httpLogState(deployments[0], app.HTTPLogs{
						Hosts: []string{"web.apps.example.com"},
						Lines: httpRequests(now),
					})),
				section("Switching on", "Yacht turns the access log on at startup — this is the restart, not a prompt",
					httpLogState(deployments[0], app.HTTPLogs{
						Hosts: []string{"web.apps.example.com"},
						Note: "The ingress controller is not writing an access log yet. " +
							"It is switched on at startup and the controller restarts to " +
							"pick that up, so requests should start appearing within a minute.",
					})),
				section("Somebody else's controller", "not installed by k3s, so the configuration is handed over instead",
					httpLogState(deployments[0], app.HTTPLogs{
						Hosts: []string{"web.apps.example.com"},
						Note: "The ingress controller is running but is not writing an access " +
							"log, so no requests are being recorded — for this app or any other.",
						Hint: "apiVersion: helm.cattle.io/v1\nkind: HelmChartConfig\n" +
							"metadata:\n  name: traefik\n  namespace: kube-system\n" +
							"spec:\n  valuesContent: |-\n    logs:\n      access:\n" +
							"        enabled: true\n        format: json",
					})),
				section("No hostname", "nothing reaches this app through the controller, so there is nothing to record",
					httpLogState(deployments[0], app.HTTPLogs{
						Note: "This app has no hostname, so nothing reaches it through the " +
							"ingress controller and there is nothing to record.",
					})),
			),
		},
		{
			// Every state a brought domain can be in, side by side.
			//
			// These are the states that rot hardest: reaching "points
			// elsewhere" by clicking means owning a domain, pointing it at the
			// wrong place, and waiting for DNS. Nobody does that twice, so
			// nobody sees these again after the day they were written.
			file: "states-domains.html", path: "/apps/web/domains",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "web"}, {Label: "Domains"}},
			page: stack(
				section("Waiting for DNS", "the record has not appeared yet",
					CustomDomainList(domainGallery(domainAt(now, domain.StateAwaitingDNS, "")))),
				section("Points elsewhere", "resolves, but not here — and says where",
					CustomDomainList(domainGallery(domainAt(now, domain.StateMisdirected,
						"points at ghs.googlehosted.com")))),
				section("Proven, not yet routed", "between the check and the Ingress",
					CustomDomainList(domainGallery(domainAt(now, domain.StateVerified, "")))),
				section("Live, no issuer", "serving, and honest that no certificate covers it",
					CustomDomainList(domainGallery(domainAt(now, domain.StateRouted, "")))),
				section("Live, certificate requested", "an issuer is asked, and the page says so",
					CustomDomainList(issuingGallery(domainAt(now, domain.StateRouted, ""),
						orchestrator.Certificate{}))),
				section("Live, certificate issued", "served over HTTPS, renewed on its own",
					CustomDomainList(issuingGallery(domainAt(now, domain.StateRouted, ""),
						orchestrator.Certificate{Issued: true, Trusted: true, NotAfter: now.Add(89 * 24 * time.Hour)}))),
				section("Live, untrusted certificate", "issued by Let's Encrypt staging, the installer's default",
					CustomDomainList(issuingGallery(domainAt(now, domain.StateRouted, ""),
						orchestrator.Certificate{Issued: true, NotAfter: now.Add(89 * 24 * time.Hour)}))),
				section("Live, certificate not arriving", "long enough that the page asks why",
					CustomDomainList(issuingGallery(func() domain.Custom {
						c := domainAt(now, domain.StateRouted, "")
						c.VerifiedAt = now.Add(-40 * time.Minute)
						return c
					}(), orchestrator.Certificate{}))),
				section("Needs attention", "was live and stopped resolving",
					CustomDomainList(domainGallery(domainAt(now, domain.StateDrifted,
						"points at ghs.googlehosted.com")))),
				section("A resolver that will not answer", "not a verdict about the domain",
					CustomDomainList(domainGallery(func() domain.Custom {
						c := domainAt(now, domain.StateAwaitingDNS, "")
						c.LastError = `domain: the configured target "edge.example.com" does not resolve`
						return c
					}()))),
				section("Nothing claimed", "the empty state",
					CustomDomainList(NetworkingData{App: "web", Settled: true,
						Net: app.Networking{Target: "edge.example.com"}})),
			),
		},
		{
			// Networking as Railway draws it, in each state an app's
			// address can be in. A domain that is kept but not routed, and an
			// install without TCP proxies, are reached only by changing an
			// app's settings or the install's, so nobody sees them by clicking.
			file: "states-networking.html", path: "/apps/web/domains",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "web"}, {Label: "Domains"}},
			page: stack(
				section("Not public yet", "Generate Domain, with the port picker",
					NetworkingSection(networkingGallery(app.PublicDomain{
						Domain: "up.apps.example.com", Suggested: "web-production",
						Port: 3000, Suggestions: []int32{3000, 8080},
					}, app.TCPProxy{Available: true, Host: "proxy.apps.example.com", Target: 3000}))),
				section("Generated, with a TCP proxy", "the address, its port, and a public TCP port",
					NetworkingSection(networkingGallery(app.PublicDomain{
						Host: "web-production.up.apps.example.com", Label: "web-production",
						Generated: true, Routed: true, Domain: "up.apps.example.com",
						Port: 5001, Suggestions: []int32{5001, 8080},
					}, app.TCPProxy{Available: true, Host: "proxy.apps.example.com", Port: 30042, Target: 5001}))),
				section("Public ports held", "two ranges a media app advertises to its peers",
					NetworkingSection(withPublicPorts(networkingGallery(app.PublicDomain{
						Host: "web-production.up.apps.example.com", Label: "web-production",
						Generated: true, Routed: true, Domain: "up.apps.example.com",
						Port: 5001, Suggestions: []int32{5001, 8080},
					}, app.TCPProxy{Available: true, Host: "proxy.apps.example.com"}), app.PublicPorts{
						Available: true, Host: "proxy.apps.example.com",
						Ranges: []app.PublicPortRange{
							{Protocol: orchestrator.PublicPortUDP, First: 30100, Last: 30199},
							{Protocol: orchestrator.PublicPortTCP, First: 30500, Last: 30500},
						},
					}))),
				section("Public ports, none yet", "the range form, with what holding them means",
					NetworkingSection(withPublicPorts(networkingGallery(app.PublicDomain{
						Host: "web-production.up.apps.example.com", Label: "web-production",
						Generated: true, Routed: true, Domain: "up.apps.example.com",
						Port: 5001, Suggestions: []int32{5001, 8080},
					}, app.TCPProxy{Available: true, Host: "proxy.apps.example.com"}), app.PublicPorts{
						Available: true, Host: "proxy.apps.example.com",
					}))),
				section("Public ports over quota", "the form replaced by the reason",
					NetworkingSection(withPublicPorts(networkingGallery(app.PublicDomain{
						Host: "web-production.up.apps.example.com", Label: "web-production",
						Generated: true, Routed: true, Domain: "up.apps.example.com",
						Port: 5001, Suggestions: []int32{5001, 8080},
					}, app.TCPProxy{Available: true, Host: "proxy.apps.example.com"}), app.PublicPorts{
						Available: true, Host: "proxy.apps.example.com",
						Unavailable: "This team already holds all 100 public ports its quota allows. " +
							"Remove some, or ask whoever runs this install to raise it.",
					}))),
				section("Issued before names were generated", "kept where it is, and not answering without a port",
					NetworkingSection(networkingGallery(app.PublicDomain{
						Host: "web.apps.example.com", Label: "web", Domain: "up.apps.example.com",
					}, app.TCPProxy{Available: true, Host: "proxy.apps.example.com"}))),
				section("Internal, on an install without proxies", "what cannot be done, said",
					NetworkingSection(networkingGallery(app.PublicDomain{
						Unavailable: "This app is internal: it speaks something other than HTTP, on its own port. " +
							"Use a TCP proxy to reach it from outside, or make it public in its settings.",
					}, app.TCPProxy{}))),
			),
		},
		{
			// The install's DNS surface, with a target that does not resolve and
			// a domain that has drifted. Both are states an operator has to find
			// quickly and neither is reachable by clicking without owning a
			// domain and breaking it on purpose.
			file: "states-dns.html", path: "/cluster/dns",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "DNS"}},
			page: PlatformDNS(PlatformDNSData{
				DNS: cluster.DNS{
					CNAMETarget: "edge.example.com",
					TXTPrefix:   "extdns-",
					UpdatedAt:   "2026-08-01 12:00",
				},
				TargetResolves: "does not resolve",
				ResolverName:   "1.1.1.1:53",
				// Distinct hostnames. Three rows reading shop.example.com under
				// three different apps looks like a rendering fault rather than
				// three domains, which is the opposite of what a gallery is for.
				Domains: []app.InstallDomain{
					{App: "web", Custom: namedDomain(now, "shop.example.com",
						domain.StateDrifted, "points at ghs.googlehosted.com")},
					{App: "api", Custom: namedDomain(now, "api.customer.test",
						domain.StateAwaitingDNS, "")},
					{App: "shop", Custom: namedDomain(now, "store.othercustomer.test",
						domain.StateRouted, "")},
				},
			}),
		},
		{
			// Joining and draining, which are the two things on this page
			// somebody starts and then watches. Reaching any of these by
			// clicking means having a spare machine and the patience to break
			// it, which is why they rot.
			file: "states-nodes.html", path: "/cluster/nodes/yacht-w1",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "yacht-w1"}},
			page: stack(
				section("Joining", "twenty seconds in, in the kubelet's own words",
					panelWrap(bodyPad(stepList(nodeJoinSteps(orchestrator.NodeInfo{
						Name: "yacht-w3", CreatedAt: now.Add(-20 * time.Second),
						Reason:  "KubeletNotReady",
						Message: "container runtime network not ready: cni plugin not initialized",
					}, 0))))),
				section("Joined and taking work", "the finished progression",
					panelWrap(bodyPad(stepList(nodeJoinSteps(orchestrator.NodeInfo{
						Name: "yacht-w1", Ready: true, CreatedAt: now.Add(-3 * time.Hour),
					}, 31))))),
				section("Not coming up", "past the point where waiting is the answer",
					panelWrap(bodyPad(stepList(nodeJoinSteps(orchestrator.NodeInfo{
						Name: "yacht-w4", CreatedAt: now.Add(-2 * time.Hour),
						Reason: "KubeletNotReady",
					}, 0))))),
				section("Draining", "counting down, with one that will not move",
					panelWrap(bodyPad(stepList(nodeDrainSteps(NodeDetailData{
						Node: orchestrator.NodeInfo{Name: "yacht-w2", Unschedulable: true},
						Pods: []orchestrator.PodInfo{
							{Name: "web-1", DrainMoves: true},
							{Name: "api-1", DrainMoves: true},
							{Name: "postgres-0", DrainMoves: false},
						},
					}))))),
				section("Blocked", "only local storage left, so it will not empty on its own",
					panelWrap(bodyPad(stepList(nodeDrainSteps(NodeDetailData{
						Node: orchestrator.NodeInfo{Name: "yacht-w2", Unschedulable: true},
						Pods: []orchestrator.PodInfo{{Name: "postgres-0", DrainMoves: false}},
					}))))),
			),
		},
		{
			// Retiring, half way: one app moved, one moving, one waiting, and
			// what Yacht does not manage queued behind them. The page a hosting
			// business watches while it swaps a small machine for a bigger one.
			file: "states-node-retiring.html", path: "/cluster/nodes/yacht-w1",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "yacht-w1"}},
			page:   NodeDetail(retiringGallery(now)),
		},
		{
			// Retired down to a database whose volume lives on the machine:
			// listed as staying, with its size, and removal offered with the
			// warning that the volume goes with it.
			file: "states-node-pinned.html", path: "/cluster/nodes/yacht-w1",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "yacht-w1"}},
			page:   NodeDetail(pinnedGallery(now)),
		},
		{
			// The reworked settings, for both kinds of app. A Git app shows a
			// connected repository and a locked image; an image app shows the
			// image and no repository at all — two different pages from one
			// template, and the pair is what a change here has to keep working.
			file: "states-settings-app.html", path: "/apps/api/settings",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "api"}, {Label: "Settings"}},
			page: stack(
				section("From a repository", "a connection, a branch, and an image it does not own",
					appSettings(settingsGallery(gitApp, 2000, 2<<30))),
				section("From an image", "no repository, and the image is the thing to change",
					appSettings(settingsGallery(running, 8000, 16<<30))),
			),
		},
		{
			// Deploy on push, in each state it can be in. The secret is only
			// ever on screen in the second; the rest say how to get it again.
			file: "states-push.html", path: "/apps/api/settings",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "api"}, {Label: "Settings"}},
			page: stack(
				section("Off", "what turning it on does, before it is on",
					appPushSection(pushGallery(gitApp, app.Hook{}, "", true))),
				section("Just turned on", "the one render that shows the secret",
					appPushSection(pushGallery(gitApp, app.Hook{Enabled: true, CreatedAt: now},
						"3f9c2a7be41d05c86e1f7a2b9d4c3e8f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d", true))),
				section("Working", "the last delivery, and a push waiting for the deploy before it",
					appPushSection(pushGallery(gitApp, app.Hook{
						Enabled: true, CreatedAt: now.Add(-72 * time.Hour),
						LastDelivery:   "Queued 9e41d05 — it deploys when the deploy in flight ends.",
						LastDeliveryAt: now.Add(-40 * time.Second), Pending: true,
					}, "", true))),
				section("No public URL", "the address may be a tunnel the Git host cannot reach",
					appPushSection(pushGallery(gitApp, app.Hook{
						Enabled: true, CreatedAt: now.Add(-5 * time.Minute),
					}, "", false))),
			),
		},
		{
			file: "states-cluster.html", path: "/cluster/nodes",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "Cluster"}},
			page: Cluster(ClusterData{
				Tab: "nodes", OK: true, Summary: summary, Nodes: nodes,
			}),
		},
		{
			// An install grown into a second place. Reaching it by clicking
			// means machines at two hosting companies, which is why it is here.
			file: "states-cluster-sites.html", path: "/cluster/nodes",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "Cluster"}},
			page: Cluster(ClusterData{
				Tab: "nodes", OK: true, Summary: summary, Nodes: sitedNodes(nodes),
			}),
		},
		{
			// The command for a machine at another site, behind NAT, with the
			// ports it needs said beside it.
			file: "states-node-join.html", path: "/cluster/nodes/add",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "Add node"}},
			page: func() templ.Component {
				m := cluster.Machine{Pool: "apps", Site: "dar-b", PublicIP: "198.51.100.24"}
				return AddNode(AddNodeData{
					Settings: cluster.Settings{
						ServerURL: "https://203.0.113.10:6443", TokenSet: true,
						UpdatedAt: "2026-09-01 09:30",
					},
					Configured: true,
					Command: cluster.BuildCommand("https://203.0.113.10:6443",
						"K10c0ffee…::server:5ecret", m),
					Machine:   m,
					ClusterOK: true,
					Nodes: append(sitedNodes(nodes), orchestrator.NodeInfo{
						Name: "yacht-dar-b-1", Site: "dar-b", Pool: "apps",
						Version: "v1.36.2+k3s1", OS: "linux", Architecture: "amd64",
						CreatedAt: now.Add(-40 * time.Second),
						Reason:    "KubeletNotReady",
						Message:   "container runtime network not ready: cni plugin not initialized",
					}),
				})
			}(),
		},
		{
			file: "states-pods.html", path: "/cluster/pods",
			crumbs: []Crumb{{Label: "Admin", Href: "/cluster/nodes"}, {Label: "Cluster"}},
			page: Cluster(ClusterData{
				Tab: "pods", OK: true, Summary: summary, Pods: pods,
			}),
		},
		{
			file: "states-form.html", path: "/apps/new",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "New"}},
			page: NewApp(NewAppData{
				Error: `app: name already in use`,
				Form: NewAppForm{
					Name: "web", Image: "nginx:alpine", Port: "8080", Replicas: "2",
					Env: "LOG_LEVEL=info\nNODE_ENV=production",
				},
			}),
		},
		{
			file: "states-settings.html", path: "/settings",
			crumbs: []Crumb{{Label: "Settings"}},
			page: Settings(SettingsData{
				OwnerID: "owner-local", OwnerName: "Eric", Authenticated: true,
				Version: "v0.1.0", ClusterOK: true,
				AppDomain: "apps.example.com", WildcardTLS: true,
			}),
		},
		{
			file: "states-sign-in.html", path: "/sign-in", bare: true,
			page: stack(
				section("Sign in", "both ways in, offered to everybody before anything is known about them",
					SignIn(SignInData{})),
				section("Refused",
					"a rejected address, and the one message every failed password gets — "+
						"an unknown address, an address with no password and a wrong "+
						"password all read the same",
					stack(
						SignIn(SignInData{
							Email: "not an address",
							Error: "That does not look like an email address.",
						}),
						SignIn(SignInData{
							Email:  "person@example.com",
							Error:  "That email address and password do not match.",
							Method: SignInByPassword,
						}),
					)),
				section("Check your mail", "the same page whether or not the address is registered",
					CheckMail(false, "/sign-in")),
				section("Not on a team",
					"a proven person on no team, while accounts are by invitation — removed from "+
						"theirs, or invited and signed in without the invitation's link",
					NoTeam("https://example.com/request-access")),
			),
		},
		{
			file: "states-account.html", path: "/account",
			crumbs: []Crumb{{Label: "Account"}},
			page: stack(
				section("No password, signed in a moment ago",
					"the offer to add one",
					Account(AccountData{
						Email: "person@example.com", Name: "Eric",
						Team: "Codeblock", Role: "owner", Since: "4 August 2026",
						MinLength: account.MinPasswordLength, RecentAuth: true,
					})),
				section("No password, and this session is old",
					"not a disabled form — a control that leads only to a refusal "+
						"tells somebody they have a permission they do not",
					Account(AccountData{
						Email: "person@example.com", Name: "Eric",
						Team: "Codeblock", Role: "owner", Since: "4 August 2026",
						MinLength: account.MinPasswordLength,
					})),
				section("Has a password",
					"the current one is required, because this session is no longer fresh",
					Account(AccountData{
						Email: "person@example.com", Name: "Eric",
						Team: "Codeblock", Role: "owner", Since: "4 August 2026",
						MinLength: account.MinPasswordLength, HasPassword: true,
					})),
				section("Has a password, and has just signed in",
					"the current one becomes optional — this is what makes a "+
						"forgotten password recoverable without a second kind of mailed token",
					Account(AccountData{
						Email: "person@example.com", Name: "Eric",
						Team: "Codeblock", Role: "owner", Since: "4 August 2026",
						MinLength:   account.MinPasswordLength,
						HasPassword: true, RecentAuth: true,
					})),
				section("Refused", "what the page says when the two boxes disagree",
					Account(AccountData{
						Email: "person@example.com", Name: "Eric",
						Team: "Codeblock", Role: "owner", Since: "4 August 2026",
						MinLength: account.MinPasswordLength, HasPassword: true, RecentAuth: true,
						Error: "Those two passwords are not the same.",
					})),
			),
		},
		{
			file: "states-overview.html", path: "/",
			crumbs: []Crumb{{Label: "Overview"}},
			page: Overview(OverviewData{Operator: true,
				OwnerName: "Eric", ClusterOK: true, AppCount: 6,
				Summary: summary, Apps: allApps, Activity: activityBusy(),
			}),
		},
		{
			file: "states-activity.html", path: "/",
			crumbs: []Crumb{{Label: "Overview"}, {Label: "Deploy activity"}},
			page: stack(
				section("Typical", "a month of ordinary deploys, one column per day",
					deployActivity(activityBusy())),
				section("Nothing yet", "a fresh install — the panel stays and says so, "+
					"rather than vanishing and leaving the reader to wonder",
					deployActivity(activityEmpty())),
				section("One busy day", "a spike twenty times the median: the scale "+
					"follows the data, so the quiet days must stay visible",
					deployActivity(activitySpike())),
				section("A bad afternoon", "failures sit at the top of each column, "+
					"where the eye lands",
					deployActivity(activityFailing())),
			),
		},
		{
			// Every pressure a quota can be under at once: comfortable, at
			// the warning line, full, over a quota the operator lowered, and
			// no quota at all. The last two are the ones nobody sees until a
			// customer asks why they cannot deploy.
			file: "states-admin-teams.html", path: "/admin/teams",
			crumbs: []Crumb{{Label: "Admin", Href: "/admin/teams"}, {Label: "Teams"}},
			page:   AdminTeams(AdminTeamsData{Accounts: true, Teams: galleryTeams(now)}),
		},
		{
			file: "states-admin-team.html", path: "/admin/teams/acme",
			crumbs: []Crumb{{Label: "Admin", Href: "/admin/teams"},
				{Label: "Teams", Href: "/admin/teams"}, {Label: "Acme Corp"}},
			page: func() templ.Component {
				teams := galleryTeams(now)
				acme, hooli, local := teams[0], teams[3], teams[2]
				return stack(
					section("Limited", "each limit beside what is committed under it",
						AdminTeam(AdminTeamData{Team: acme, Accounts: true, Form: quotaForm(acme.Quota)})),
					section("Refused", "a value that is not a number, kept exactly as typed",
						AdminTeam(AdminTeamData{Team: acme, Accounts: true,
							Form:  QuotaForm{Apps: "10", CPU: "three", Memory: "8", Storage: "50"},
							Error: `CPU must be a number — "three" is not one`})),
					section("Over a lowered quota", "nothing stopped; nothing more committed until it is back under",
						AdminTeam(AdminTeamData{Team: hooli, Accounts: true, Form: quotaForm(hooli.Quota)})),
					section("Never limited", "a team nobody has set a quota for",
						AdminTeam(AdminTeamData{Team: local, Accounts: true, Form: quotaForm(local.Quota)})),
				)
			}(),
		},
		{
			// Support access, in every shape the team page can be in: offered
			// with a record behind it, in progress, never used, and off
			// because nobody is named — where the page says what would turn
			// it on rather than leaving the section out.
			file: "states-admin-team-support.html", path: "/admin/teams/acme",
			crumbs: []Crumb{{Label: "Admin", Href: "/admin/teams"},
				{Label: "Teams", Href: "/admin/teams"}, {Label: "Acme Corp"}},
			page: func() templ.Component {
				acme := galleryTeams(now)[0]
				events := galleryImpersonation(now)
				panel := func(p ActingPanel) templ.Component {
					return actingSection(AdminTeamData{Team: acme, Accounts: true, Acting: p})
				}
				return stack(
					section("On the team's page", "support access sits under the quota, with the record",
						AdminTeam(AdminTeamData{Team: acme, Accounts: true, Form: quotaForm(acme.Quota),
							Acting: ActingPanel{Shown: true, Available: true, Events: events}})),
					section("Acting now", "the way out is here as well as in the banner",
						panel(ActingPanel{Shown: true, Available: true, Now: true, Events: events[:1]})),
					section("Never used", "an install where nobody has acted as this team",
						panel(ActingPanel{Shown: true, Available: true})),
					section("No operators named", "every team owner would be an operator, so it is off — and says why",
						panel(ActingPanel{Shown: true, Available: false})),
				)
			}(),
		},
		{
			// A customer's overview, as the operator acting as it sees it:
			// the notice above everything, with the way out beside it.
			file: "states-acting.html", path: "/", actingAs: "Acme Corp",
			crumbs: []Crumb{{Label: "Overview"}},
			page: Overview(OverviewData{Operator: true,
				OwnerName: "Acme Corp", ClusterOK: true, AppCount: 6,
				Summary: summary, Apps: allApps, Activity: activityBusy(),
			}),
		},
		{
			// Committed past the warning line on CPU and not on memory, with
			// one node cordoned: the page has to say which, and count the
			// cordoned machine as no room at all.
			file: "states-admin-capacity.html", path: "/admin/capacity",
			crumbs: []Crumb{{Label: "Admin", Href: "/admin/teams"}, {Label: "Capacity"}},
			page: func() templ.Component {
				d := CapacityData{OK: true, CanAddNode: true}
				d.addNodes(nodes)
				d.addTeams(galleryTeams(now))
				return AdminCapacity(d)
			}(),
		},
		{
			// The same install under a policy: CPU sold twice with a tenth
			// kept back, storage counted, enforced — memory past the warning
			// line, a week of demand turned away, and the bucket store's
			// 20 GiB disk filling past the warning line too.
			file: "states-admin-capacity-policy.html", path: "/admin/capacity",
			crumbs: []Crumb{{Label: "Admin", Href: "/admin/teams"}, {Label: "Capacity"}},
			page: func() templ.Component {
				snap := galleryCapacity(nodes, now, galleryPolicy(2, 10), 2)
				snap.Buckets = &app.BucketCapacity{Known: true, Total: 20 << 30, Reserve: 2 << 30,
					Usable: 18 << 30, Used: 15<<30 + 400<<20, Free: 2<<30 + 624<<20, Buckets: 12, Stored: 14<<30 + 900<<20}
				d := CapacityData{OK: true, CanAddNode: true, Form: capacityPolicyForm(snap.Policy),
					Refusals: galleryRefusals(now)}
				d.addSnapshot(snap)
				d.addTeams(galleryTeams(now))
				return AdminCapacity(d)
			}(),
		},
		{
			// The operator's alert past the warning line, and the overview's
			// card saying how much is sold.
			file: "states-capacity-banner.html", path: "/",
			crumbs: []Crumb{{Label: "Overview"}},
			banner: capacityBanner(capacityAlert{
				Snapshot: galleryCapacity(nodes, now, galleryPolicy(2, 10), 0), CanAddNode: true,
			}),
			page: func() templ.Component {
				snap := galleryCapacity(nodes, now, galleryPolicy(2, 10), 0)
				return Overview(OverviewData{Operator: true,
					OwnerName: "Eric", ClusterOK: true, AppCount: 6,
					Summary: summary, Apps: allApps, Activity: activityBusy(), Capacity: &snap,
				})
			}(),
		},
		{
			// Sold out, with customers refused, while acting as one of them:
			// the acting notice first, the alert under it.
			file: "states-capacity-banner-full.html", path: "/", actingAs: "Acme Corp",
			crumbs: []Crumb{{Label: "Overview"}},
			banner: capacityBanner(capacityAlert{
				Snapshot: galleryCapacity(nodes, now, galleryPolicy(1, 25), 4), CanAddNode: true,
			}),
			page: func() templ.Component {
				snap := galleryCapacity(nodes, now, galleryPolicy(1, 25), 4)
				return Overview(OverviewData{Operator: true,
					OwnerName: "Acme Corp", ClusterOK: true, AppCount: 6,
					Summary: summary, Apps: allApps, Activity: activityBusy(), Capacity: &snap,
				})
			}(),
		},
		{
			// An app asleep: distinct from stopped in the list and on its
			// page, since when, its last request, and Wake now.
			file: "states-sleeping.html", path: "/apps/web",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "web"}},
			page: func() templ.Component {
				asleep := sleepingGallery(running, now)
				return stack(
					section("Asleep", "hollow dot, not stopped; Wake now instead of Sleep now",
						AppDetail(AppDetailData{
							App: asleep, Siblings: []app.App{asleep, degraded, pending, stopped},
							Deployments: deployments[1:2], Sleep: sleepStatusGallery(asleep, now),
						})),
					section("In a list", "sleeping beside running and stopped",
						panelWrap(appRows([]app.App{asleep, degraded, stopped}))),
				)
			}(),
		},
		{
			// The app's sleep setting, following its team, with its history.
			file: "states-sleep-settings.html", path: "/apps/web/settings",
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "web"}, {Label: "Settings"}},
			page: func() templ.Component {
				d := settingsGallery(running, 8000, 16<<30)
				st := sleepStatusGallery(running, now)
				d.Sleep = st
				return appSleepSection(d)
			}(),
		},
		{
			// The waker's page, in each of its three states, as a browser
			// visiting a sleeping app sees it.
			file: "states-waking.html", path: "/", standalone: true,
			page: WakingPage(WakingData{Brand: "Kilicore", App: "shop", State: wakeStarting, Refresh: 3,
				Sentence: wakeSentence("shop", wakeStarting)}),
		},
		{
			file: "states-waking-busy.html", path: "/", standalone: true,
			page: WakingPage(WakingData{Brand: "Kilicore", App: "shop", State: wakeBusy, Refresh: 60,
				Sentence: wakeSentence("shop", wakeBusy)}),
		},
		{
			// Capacity with apps asleep: what they would take awake, and the
			// reserve kept so a quarter of them can wake at once.
			file: "states-admin-capacity-sleeping.html", path: "/admin/capacity",
			crumbs: []Crumb{{Label: "Admin", Href: "/admin/teams"}, {Label: "Capacity"}},
			page: func() templ.Component {
				p := galleryPolicy(2, 10)
				p.WakeReservePercent = 25
				snap := galleryCapacity(nodes, now, p, 1)
				snap.Sleeping = app.SleepingCapacity{
					Apps: 14, CPUMillis: 3500, MemoryBytes: 7 << 30, ReservePercent: 25,
					ReserveCPUMillis: 875, ReserveMemoryBytes: 7 << 28,
				}
				d := CapacityData{OK: true, CanAddNode: true, Sleeping: true,
					Form: capacityPolicyForm(snap.Policy), Refusals: galleryRefusals(now)}
				d.addSnapshot(snap)
				d.addTeams(galleryTeams(now))
				return AdminCapacity(d)
			}(),
		},
		{
			// What a customer is told when the install is nearly full: that a
			// change may be refused, and no figure behind it.
			file: "states-room-notice.html", path: "/apps/new", customer: true,
			crumbs: []Crumb{{Label: "Apps", Href: "/apps"}, {Label: "New"}},
			page: func() templ.Component {
				b, _ := app.BlueprintFor(app.SourceImage)
				return NewApp(NewAppData{
					Source: app.SourceImage, Blueprint: b, RoomShort: true,
					Form: NewAppForm{Name: "web", Image: "nginx:alpine", Port: "8080", Replicas: "3"},
				})
			}(),
		},
	}
}

// sleepingGallery is an app asleep for the last forty minutes, last asked for
// an hour and a quarter ago.
func sleepingGallery(a app.App, now time.Time) app.App {
	since, last := now.Add(-40*time.Minute), now.Add(-75*time.Minute)
	a.Sleep = app.Sleep{
		Setting: app.SleepSetting{Mode: app.SleepInherit}, State: app.SleepAsleep,
		Since: &since, LastRequestAt: &last,
	}
	a.Status = orchestrator.AppStatus{Phase: orchestrator.PhaseStopped}
	return a
}

// sleepStatusGallery is an app following a team that sleeps after 30 idle
// minutes, with a few nights behind it.
func sleepStatusGallery(a app.App, now time.Time) *app.SleepStatus {
	team := app.SleepPolicy{Enabled: true, After: 30 * time.Minute}
	idle := int32(30)
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	st := &app.SleepStatus{
		Setting: app.SleepSetting{Mode: app.SleepInherit}, Team: team, Effective: team, Sleep: a.Sleep,
		History: []app.SleepInterval{
			{From: now.Add(-9 * time.Hour), To: at(-2 * time.Hour), IdleMinutes: &idle, WokeBy: app.WokeByRequest},
			{From: now.Add(-26 * time.Hour), To: at(-19 * time.Hour), WokeBy: app.WokeByManual},
			{From: now.Add(-50 * time.Hour), To: at(-43 * time.Hour), IdleMinutes: &idle, WokeBy: app.WokeByDeploy},
		},
	}
	if a.Sleep.Asleep() {
		st.History = append([]app.SleepInterval{{From: *a.Sleep.Since, IdleMinutes: &idle}}, st.History...)
	}
	return st
}

// galleryPolicy is an enforced policy selling CPU at a ratio and keeping a
// reserve back, with 100 GiB of storage to sell.
func galleryPolicy(cpuRatio float64, reserve int) app.CapacityPolicy {
	return app.CapacityPolicy{Enforce: true, CPURatio: cpuRatio, MemoryRatio: 1,
		ReservePercent: reserve, WarnPercent: 80, StorageBytes: 100 << 30}
}

// galleryCapacity is the gallery's install under a policy: its nodes, its
// teams' commitments, and this many refusals in the last day.
func galleryCapacity(nodes []orchestrator.NodeInfo, now time.Time, p app.CapacityPolicy, refused int) app.CapacitySnapshot {
	var used app.Usage
	for _, t := range galleryTeams(now) {
		used.Apps += t.Usage.Apps
		used.CPUMillis += t.Usage.CPUMillis
		used.MemoryBytes += t.Usage.MemoryBytes
		used.StorageBytes += t.Usage.StorageBytes
	}
	return app.NewCapacitySnapshot(p, app.RoomOf(nodes), used, refused)
}

// galleryRefusals is a week of changes refused for want of room, newest first.
func galleryRefusals(now time.Time) []app.CapacityRefusal {
	r := func(ago time.Duration, team, name, resource string, short int64) app.CapacityRefusal {
		return app.CapacityRefusal{ID: uuid.New(), TeamID: team, TeamName: name,
			Resource: resource, Shortfall: short, At: now.Add(-ago)}
	}
	return []app.CapacityRefusal{
		r(40*time.Minute, "acme", "Acme Corp", "memory", 1<<30+512<<20),
		r(3*time.Hour, "northwind", "Northwind", "memory", 256<<20),
		r(2*24*time.Hour, "acme", "Acme Corp", "cpu", 1500),
		r(5*24*time.Hour, "hooli", "Hooli", "storage", 20<<30),
	}
}

// galleryImpersonation is a week of support visits to one team, newest first.
func galleryImpersonation(now time.Time) []account.ImpersonationEvent {
	ev := func(ago time.Duration, who, action string) account.ImpersonationEvent {
		return account.ImpersonationEvent{
			ID: uuid.New(), TeamID: "acme", UserID: uuid.New(),
			OperatorEmail: who, Action: action, At: now.Add(-ago),
		}
	}
	return []account.ImpersonationEvent{
		ev(20*time.Minute, "amina@yacht.example", account.ImpersonationStart),
		ev(26*time.Hour, "amina@yacht.example", account.ImpersonationStop),
		ev(27*time.Hour, "amina@yacht.example", account.ImpersonationStart),
		ev(5*24*time.Hour, "joseph@yacht.example", account.ImpersonationStop),
		ev(5*24*time.Hour+40*time.Minute, "joseph@yacht.example", account.ImpersonationStart),
	}
}

// galleryTeams is an install hosting four teams, each under a different kind
// of quota pressure. Sized against the gallery's nodes so the capacity page
// lands just past its warning line on CPU and just short of it on memory.
func galleryTeams(now time.Time) []app.TeamUsage {
	set := now.Add(-72 * time.Hour)
	lowered := now.Add(-2 * time.Hour)
	return []app.TeamUsage{
		{
			TeamID: "acme", TeamName: "Acme Corp", Members: 6, QuotaSetAt: &set,
			Usage: app.Usage{Apps: 7, CPUMillis: 2400, MemoryBytes: 5<<30 + 512<<20, StorageBytes: 40 << 30},
			Quota: app.Quota{Apps: 10, CPUMillis: 3000, MemoryBytes: 8 << 30, StorageBytes: 50 << 30},
		},
		{
			TeamID: "northwind", TeamName: "Northwind", Members: 2, QuotaSetAt: &set,
			Usage: app.Usage{Apps: 3, CPUMillis: 1200, MemoryBytes: 1<<30 + 256<<20, StorageBytes: 2 << 30},
			Quota: app.Quota{Apps: 3, MemoryBytes: 4 << 30},
		},
		{
			TeamID: "owner-local", TeamName: "Local", Members: 1,
			Usage: app.Usage{Apps: 4, CPUMillis: 600, MemoryBytes: 1<<30 + 512<<20, StorageBytes: 10 << 30},
		},
		{
			TeamID: "hooli", TeamName: "Hooli", Members: 3, QuotaSetAt: &lowered,
			Usage: app.Usage{Apps: 2, CPUMillis: 960, MemoryBytes: 1 << 30},
			Quota: app.Quota{CPUMillis: 500},
		},
	}
}

// activityDays builds a window ending today, so the axis labels read as real
// dates rather than as an epoch.
func activityDays(n int) []app.DeployDay {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	days := make([]app.DeployDay, n)
	for i := range days {
		days[i].Day = today.AddDate(0, 0, -(n - 1 - i))
	}
	return days
}

// total rolls the per-day counts up, so a gallery fixture cannot state a total
// that its own columns contradict.
func activityFrom(days []app.DeployDay) app.DeployActivity {
	a := app.DeployActivity{Days: days}
	for _, d := range days {
		a.Succeeded += d.Succeeded
		a.Failed += d.Failed
		a.Cancelled += d.Cancelled
		a.Running += d.Running
	}
	return a
}

func activityBusy() app.DeployActivity {
	days := activityDays(30)
	pattern := []int{0, 2, 1, 0, 4, 3, 1, 0, 0, 5, 2, 1, 3, 0, 2}
	for i := range days {
		n := pattern[i%len(pattern)]
		days[i].Succeeded = n
		if i%9 == 4 && n > 0 {
			days[i].Succeeded = n - 1
			days[i].Failed = 1
		}
	}
	days[len(days)-1].Running = 1
	return activityFrom(days)
}

func activityEmpty() app.DeployActivity {
	return activityFrom(activityDays(30))
}

func activitySpike() app.DeployActivity {
	days := activityDays(30)
	for i := range days {
		if i%3 == 0 {
			days[i].Succeeded = 1
		}
	}
	days[20].Succeeded = 20
	return activityFrom(days)
}

func activityFailing() app.DeployActivity {
	days := activityDays(30)
	for i := range days {
		switch {
		case i > 24:
			days[i].Failed = 3
			days[i].Succeeded = 1
		case i%2 == 0:
			days[i].Succeeded = 2
		}
	}
	days[27].Cancelled = 2
	return activityFrom(days)
}

// domainAt builds a claim sitting in one state, with the timestamps that state
// would plausibly carry.
//
// The times matter to the picture: a domain that has been waiting eleven
// minutes reads differently from one checked four seconds ago, and the line
// under the steps is the part somebody uses to decide whether anything is still
// happening.
func domainAt(now time.Time, state domain.State, observed string) domain.Custom {
	c := domain.Custom{
		ID:            uuid.New(),
		Host:          "shop.example.com",
		Target:        "edge.example.com",
		State:         state,
		Observed:      observed,
		CreatedAt:     now.Add(-11 * time.Minute),
		LastCheckedAt: now.Add(-4 * time.Second),
		NextCheckAt:   now.Add(6 * time.Second),
		Attempts:      3,
	}
	if state.Routable() {
		c.VerifiedAt = now.Add(-9 * time.Minute)
	}
	if state == domain.StateRouted {
		// Settled, so the page stops asking — and the gallery shows the version
		// without the polling attribute, which is the one most people see.
		c.NextCheckAt = now.Add(6 * time.Hour)
	}
	return c
}

// settingsGallery builds the settings tab with its sliders already sized.
//
// The ceilings are passed in rather than read from a cluster, so the gallery
// can show both a small install and a large one — a track whose maximum is two
// cores and one whose maximum is eight look quite different, and only one of
// them is what most people will see.
func settingsGallery(a app.App, cpuMax, memMax int64) AppDetailData {
	return AppDetailData{
		App:           a,
		Tab:           "settings",
		CPULimit:      cpuSlider("cpu_limit", "CPU", a.CPULimit, "500m", cpuMax),
		MemoryLimit:   memSlider("memory_limit", "Memory", a.MemoryLimit, "512Mi", memMax),
		CPURequest:    cpuSlider("cpu_request", "CPU", a.CPURequest, "100m", cpuMax),
		MemoryRequest: memSlider("memory_request", "Memory", a.MemoryRequest, "128Mi", memMax),
	}
}

// pushGallery is the settings data deploy on push reads.
func pushGallery(a app.App, hook app.Hook, secret string, public bool) AppDetailData {
	d := settingsGallery(a, 2000, 2<<30)
	d.HooksOn, d.Hook, d.HookSecret, d.HookURLPublic = true, hook, secret, public
	host := "https://yacht.example.com"
	if !public {
		host = "http://127.0.0.1:8080"
	}
	d.HookURL = host + hookPath + a.ID.String() + "/push"
	return d
}

// namedDomain is domainAt with a hostname of its own, for the install-wide
// table where several domains are shown side by side.
func namedDomain(now time.Time, host string, state domain.State, observed string) domain.Custom {
	c := domainAt(now, state, observed)
	c.Host = host
	return c
}

func domainGallery(c domain.Custom) NetworkingData {
	return NetworkingData{
		App:          "web",
		ResolverName: "1.1.1.1:53",
		Settled:      c.State.Settled(),
		Net: app.Networking{
			Managed: "web.apps.example.com",
			Target:  "edge.example.com",
			// HTTPS is enforced, which is what makes the certificate step say
			// the thing worth reading: no certificate covers a brought domain,
			// so every visitor gets a warning.
			HTTPSOnly: true,
			Custom:    []domain.Custom{c},
			Namespace: app.Namespace("owner-local", "web"),
		},
	}
}

// networkingGallery is an app's networking with pub as its public domain and
// proxy as its TCP proxy.
func networkingGallery(pub app.PublicDomain, proxy app.TCPProxy) NetworkingData {
	return NetworkingData{
		App: "web", Settled: true,
		Net: app.Networking{
			Managed: pub.Host, Target: "edge.example.com",
			Public: pub, TCPProxy: proxy,
			Private: app.PrivateEndpoint{
				Host: "web." + app.Namespace("owner-local", "web") + ".svc.cluster.local",
				Port: pub.Port,
			},
		},
	}
}

// withPublicPorts puts public ports on a networking gallery state.
func withPublicPorts(d NetworkingData, ports app.PublicPorts) NetworkingData {
	d.Net.PublicPorts = ports
	return d
}

// issuingGallery is domainGallery on an install that issues custom domains
// their own certificates, holding cert for the domain.
func issuingGallery(c domain.Custom, cert orchestrator.Certificate) NetworkingData {
	d := domainGallery(c)
	d.Net.Issuing = true
	d.Net.Certs = map[string]orchestrator.Certificate{c.Host: cert}
	d.Settled = domainsSettled(d.Net)
	return d
}

// sitedNodes is the gallery's machines split across two places, with one
// that was never given a site — which is what an install that grew looks like
// before somebody labels the first server.
func sitedNodes(nodes []orchestrator.NodeInfo) []orchestrator.NodeInfo {
	out := slices.Clone(nodes)
	out[0].Site = "dar-a"
	out[1].Site = "dar-b"
	out[1].Address = "198.51.100.24"
	return out
}

// retiringGallery is a node half way through retiring.
func retiringGallery(now time.Time) NodeDetailData {
	node := orchestrator.NodeInfo{
		Name: "yacht-w1", Ready: true, Unschedulable: true, Version: "v1.35.5+k3s1",
		OS: "linux", Architecture: "amd64", Address: "10.0.0.11",
		RetiringSince: now.Add(-4 * time.Minute),
	}
	pod := func(ns, name, app string, drain bool) orchestrator.PodInfo {
		return orchestrator.PodInfo{Name: name, Namespace: ns, App: app, Node: node.Name,
			Phase: "Running", Ready: 1, Total: 1, DrainMoves: drain}
	}
	return NodeDetailData{
		Node: node, Found: true, CanManage: true, CanRetire: true,
		Pods: []orchestrator.PodInfo{
			pod("kube-system", "coredns-7b98449c4-kq2wz", "", true),
			pod("kube-system", "svclb-traefik-4x8vd", "", false),
			pod("yacht-shop", "web-6d5f7c9b8-2xk9p", "web", true),
			pod("yacht-shop", "worker-5c7d8b6f4-m3n7q", "worker", true),
		},
		Retire: orchestrator.RetirePlan{
			Node: node.Name, Since: node.RetiringSince, Cordoned: true,
			Apps: []orchestrator.RetireApp{
				{Namespace: "yacht-shop", Name: "api", Rolling: true, Restarted: true, RolledOut: true},
				{Namespace: "yacht-shop", Name: "web", PodsHere: 1, Rolling: true, Restarted: true},
				{Namespace: "yacht-shop", Name: "worker", PodsHere: 1, Rolling: true},
			},
			Evict: []orchestrator.PodRef{{Namespace: "kube-system", Name: "coredns-7b98449c4-kq2wz"}},
		},
	}
}

// pinnedGallery is a node retired down to a pod held by its volume.
func pinnedGallery(now time.Time) NodeDetailData {
	d := retiringGallery(now)
	d.Pods = []orchestrator.PodInfo{
		{Name: "postgres-7f9c6d5b4-q9zlw", Namespace: "yacht-shop", App: "postgres", Node: d.Node.Name,
			Phase: "Running", Ready: 1, Total: 1, DrainMoves: true},
		{Name: "svclb-traefik-4x8vd", Namespace: "kube-system", Node: d.Node.Name,
			Phase: "Running", Ready: 1, Total: 1},
	}
	d.Retire.Apps = []orchestrator.RetireApp{
		{Namespace: "yacht-shop", Name: "api", Rolling: true, Restarted: true, RolledOut: true},
		{Namespace: "yacht-shop", Name: "web", Rolling: true, Restarted: true, RolledOut: true},
		{Namespace: "yacht-shop", Name: "worker", Rolling: true, Restarted: true, RolledOut: true},
	}
	d.Retire.Evict = nil
	d.Retire.Pinned = []orchestrator.PinnedPod{{
		Namespace: "yacht-shop", Name: "postgres-7f9c6d5b4-q9zlw", App: "postgres",
		Claim: "postgres-data", SizeBytes: 20 << 30,
	}}
	d.Removable = true
	return d
}

// bodyPad puts a component inside a panel body, for components that are
// normally rendered into one rather than being a whole panel themselves.
func bodyPad(inner templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if _, err := w.Write([]byte(`<div class="panel-body">`)); err != nil {
			return err
		}
		if err := inner.Render(ctx, w); err != nil {
			return err
		}
		_, err := w.Write([]byte(`</div>`))
		return err
	})
}

// httpLogState builds one state of the HTTP logs tab, through the same paging
// the server uses.
//
// Calling pageHTTP rather than filling the page fields by hand, because the
// chart, the method picker and the request count are all derived there — a
// gallery that assembled them itself would be rendering a state the product
// cannot produce, which is the one thing a gallery must not do.
func httpLogState(deploy app.Deployment, http app.HTTPLogs) templ.Component {
	d := DeployLogsData{
		App:  "web",
		View: viewHTTP,
		Deploy: app.DeployLogs{
			Deployment: deploy,
			Live:       true,
		},
		HTTP: http,
	}
	d.pageHTTP(httptest.NewRequest("GET", "/apps/web/deployments/"+
		deploy.ID.String()+"/logs?view=http", nil), "web", deploy.ID)
	return panelWrap(DeployLogPanel(d))
}

// httpRequests is a few minutes of traffic, with enough failures in it that the
// timeline has something to colour.
//
// Timed in UTC, because that is what the product has. Traefik logs StartUTC and
// parseAccessLine keeps the location it came with, so the rows and the timeline
// above them are both drawn on a UTC clock. A fixture in local time renders a
// panel whose chart and rows disagree by the machine's offset — a split the
// product cannot produce, and the one thing a gallery must never show.
func httpRequests(now time.Time) []orchestrator.HTTPLogLine {
	now = now.UTC()

	shape := []struct {
		ago    time.Duration
		method string
		path   string
		status int
		ms     int
	}{
		{9 * time.Minute, "GET", "/", 200, 12},
		{8 * time.Minute, "GET", "/assets/app.css", 200, 3},
		{7 * time.Minute, "POST", "/api/sessions", 201, 88},
		{6 * time.Minute, "GET", "/api/me", 200, 21},
		{5 * time.Minute, "GET", "/api/orders?page=2", 200, 143},
		{4 * time.Minute, "POST", "/api/orders", 500, 1902},
		{3 * time.Minute, "POST", "/api/orders", 500, 2011},
		{2 * time.Minute, "GET", "/api/orders/8871", 404, 9},
		{90 * time.Second, "DELETE", "/api/sessions", 204, 14},
		{30 * time.Second, "GET", "/healthz", 200, 1},
	}

	out := make([]orchestrator.HTTPLogLine, 0, len(shape))
	for _, s := range shape {
		out = append(out, orchestrator.HTTPLogLine{
			At: now.Add(-s.ago), Host: "web.apps.example.com",
			Method: s.method, Path: s.path, Protocol: "HTTP/1.1",
			Status: s.status, Bytes: 1024, Client: "203.0.113.17",
			Duration: time.Duration(s.ms) * time.Millisecond,
		})
	}
	return out
}

// panelWrap puts a component inside the standard panel chrome, so gallery
// sections match how the component appears in the product.
func panelWrap(inner templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if _, err := w.Write([]byte(`<div class="panel">`)); err != nil {
			return err
		}
		if err := inner.Render(ctx, w); err != nil {
			return err
		}
		_, err := w.Write([]byte(`</div>`))
		return err
	})
}
