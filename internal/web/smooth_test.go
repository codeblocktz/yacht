package web

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

// A poll that replaces what it polls closes the sections somebody opened in it,
// takes the focus and the scroll, and restarts its animations, every few
// seconds. The ones here are morphed. A one-off ("load") has nothing to keep.
func TestEveryPollMorphs(t *testing.T) {
	files, err := fs.Glob(os.DirFS("."), "*.templ")
	if err != nil {
		t.Fatal(err)
	}
	tag := regexp.MustCompile(`(?s)<[a-z]+\s[^<]*?hx-trigger=("[^"]*every[^"]*"|\{ deploymentsPoll\(d\) \})[^<]*`)
	polls := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, el := range tag.FindAllString(string(b), -1) {
			polls++
			if !strings.Contains(el, `hx-swap="morph:`) {
				t.Errorf("%s: a polled element is not morphed: %.160s", f, el)
			}
		}
	}
	if polls < 8 {
		t.Errorf("found %d polled elements, want at least 8: the pattern no longer finds them", polls)
	}
}

// hx-swap="morph:…" without the extension swaps nothing, and smooth.js sets the
// extension's defaults, so it has to come after it.
func TestTheLayoutMorphs(t *testing.T) {
	h := testServer(t, Options{Apps: newFakeApps(sampleApp("owner-1", "web"))})
	for _, path := range []string{"/", "/projects/default"} {
		body := get(t, h, path).Body.String()
		if !strings.Contains(body, `hx-ext="morph"`) {
			t.Errorf("%s: the morph extension is not on", path)
		}
		at := -1
		for _, js := range []string{"htmx.min.js", "idiomorph-ext.min.js", "smooth.js"} {
			i := strings.Index(body, "/assets/js/"+js)
			if i <= at {
				t.Errorf("%s: %s is missing or out of order", path, js)
			}
			at = i
		}
		if strings.Count(body, `getItem("yacht-place") || "null"`) != 1 {
			t.Errorf("%s: nothing puts the page back where the last one was", path)
		}
	}
}

// The cards are placed by a script in the page, after everything it measures
// and with no library to wait for. Left to canvas.js they were painted in one
// place and moved to another a third of a second later.
func TestTheCanvasIsPlacedBeforeItIsPainted(t *testing.T) {
	h := testServer(t, Options{Apps: newFakeApps(sampleApp("owner-1", "web"))})
	for _, path := range []string{"/projects/default", "/apps/web"} {
		body := get(t, h, path).Body.String()
		hold := strings.Index(body, `classList.add("canvas-placing")`)
		cards := strings.Index(body, `class="canvas-inner"`)
		place := strings.Index(body, `window.yachtCanvasView = view`)
		if hold < 0 || cards < hold || place < cards {
			t.Errorf("%s: want the cards held (%d), drawn (%d), then placed (%d)", path, hold, cards, place)
		}
		if sheet := strings.Index(body, `id="canvas-sheet"`); path == "/apps/web" && (sheet < 0 || place < sheet) {
			t.Errorf("%s: the panel (%d) is measured before it is there (%d)", path, sheet, place)
		}
	}
	js, err := assetsFS.ReadFile("assets/js/canvas.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), "view = window.yachtCanvasView") {
		t.Error("canvas.js works the view out again rather than taking it over")
	}
}

// The words are announced from a region of their own, so the toast is not taken
// out and put back in front of whoever is looking at it.
func TestAToastIsAnnouncedWithoutBeingMoved(t *testing.T) {
	page := renderToString(t, toastHost(&Flash{Text: "Saved"}))
	live := regexp.MustCompile(`<div class="sr-only" data-toast-live role="status" aria-live="polite"></div>`)
	if !live.MatchString(page) {
		t.Errorf("no empty live region: %s", page)
	}
	if strings.Count(page, "aria-live") != 1 {
		t.Error("the visible host is a live region too: the message would be read twice")
	}
}
