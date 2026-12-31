// Keeps the page still while it changes.
//
// Two things in here. The polled parts of a page are morphed into their next
// state (idiomorph, asked for by hx-swap="morph:…") rather than thrown away
// and drawn again, and this says what a morph must leave alone. And a form
// post is a full page load, so this notes where the page had got to as it
// goes, for settleScript in the layout to put back before the next one is
// first painted.
//
// Nothing depends on it: without it a poll replaces what it polls and a saved
// form comes back at the top of the page.
(function () {
  "use strict";

  var root = document.documentElement;

  /* ---- morphing ---- */

  if (window.Idiomorph) {
    var defaults = window.Idiomorph.defaults;
    // What somebody is typing is theirs until they leave the field.
    defaults.ignoreActiveValue = true;
    defaults.callbacks.beforeAttributeUpdated = function (name, el, kind) {
      // Open or shut is the reader's choice, once the page has drawn it.
      if (name === "open" && /^(DETAILS|DIALOG)$/.test(el.tagName)) return false;
      if (kind !== "remove") return true;
      // Put there by a script, so never in what the server sends: a menu that
      // is open, a button already pressed and waiting on its answer.
      if (name.indexOf("data-tui-") === 0) return false;
      if (name === "aria-busy" && el.classList.contains("btn")) return false;
      return true;
    };
  }

  /* ---- between pages ---- */

  // Whether this page is going because of a form. A link leads somewhere new,
  // which starts at its top; a form usually leads back here.
  var posted = false;
  document.addEventListener("submit", function (event) {
    posted = !event.defaultPrevented;
  });

  function scrollOf(selector) {
    var el = document.querySelector(selector);
    return el ? el.scrollTop : 0;
  }

  window.addEventListener("pagehide", function () {
    var canvas = document.querySelector("[data-canvas]");
    var sheet = document.querySelector("#canvas-sheet dialog[open]");
    try {
      sessionStorage.setItem("yacht-place", JSON.stringify({
        at: Date.now(),
        path: location.pathname + location.search,
        posted: posted,
        sheet: !!sheet,
        main: scrollOf(".project-page") || scrollOf("#main-content"),
        panel: scrollOf("#canvas-sheet .canvas-sheet-body"),
        sidebar: scrollOf(".sidebar-body"),
        canvas: canvas ? canvas.dataset.project + "/" + canvas.dataset.environment : "",
        view: canvas && window.yachtCanvasView ? window.yachtCanvasView : null,
      }));
    } catch (e) {
      /* No storage: the next page starts at its top. */
    }
  });

  // The panel was put back without its entrance (settleScript). From here on
  // it comes and goes as it always does.
  function release() {
    window.requestAnimationFrame(function () {
      window.requestAnimationFrame(function () {
        root.removeAttribute("data-still");
      });
    });
  }
  if (document.readyState === "complete") release();
  else window.addEventListener("load", release);
})();
