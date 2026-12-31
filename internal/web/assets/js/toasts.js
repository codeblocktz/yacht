// Announces and dismisses the message a redirect carried.
//
// The server renders the toast into the live region already, so it is on screen
// and readable before this runs. Two things are left that markup cannot do.
//
// First, announcement. A live region reports what changes inside it, and content
// present in the initial HTML never changed — so a server-rendered toast is
// silent to a screen reader. Copying its words into the empty region beside it
// is the change the region needs to see; the toast itself is not touched.
//
// Second, dismissal. Without this script the toast simply stays, which is a
// worse default than disappearing only for the messages that can afford to.
(function () {
	"use strict";

	// How long a message stays before it leaves on its own.
	//
	// Failures never leave. A toast is not a place to put something the person
	// has to act on, and a message that says the thing they asked for did not
	// happen is exactly that — it waits to be dismissed deliberately.
	var DISMISS_MS = 6000;

	function announce(toast) {
		var live = document.querySelector("[data-toast-live]");
		var body = toast.querySelector(".toast-body");
		if (!live || !body) return;
		// Failures interrupt; everything else waits for a pause in whatever the
		// person is doing. Set a frame before the words land, so the region is
		// already in the right mode, and has been seen empty.
		live.setAttribute("aria-live", toast.hasAttribute("data-toast-assertive") ? "assertive" : "polite");
		window.requestAnimationFrame(function () {
			live.textContent = body.textContent;
		});
	}

	// Fades, then goes. The timer rather than transitionend, which never comes
	// for a page in the background or under reduced motion.
	function dismiss(toast) {
		toast.classList.add("toast-leaving");
		window.setTimeout(function () {
			toast.remove();
		}, 160);
	}

	function init(host) {
		var toast = host.querySelector("[data-toast]");
		if (!toast) return;

		var close = toast.querySelector("[data-toast-close]");
		if (close) {
			close.addEventListener("click", function () {
				dismiss(toast);
			});
		}

		announce(toast);

		if (toast.hasAttribute("data-toast-assertive")) return;

		var timer = window.setTimeout(function () {
			dismiss(toast);
		}, DISMISS_MS);

		// Reading it, or tabbed into it, means it is still wanted. Cancelled
		// rather than restarted on leaving: something read once does not need a
		// second full countdown, and re-arming makes a toast the pointer merely
		// crossed outlive one it did not.
		toast.addEventListener("mouseenter", function () {
			window.clearTimeout(timer);
		});
		toast.addEventListener("focusin", function () {
			window.clearTimeout(timer);
		});
	}

	function start() {
		document.querySelectorAll("[data-toast-host]").forEach(init);
	}

	if (document.readyState === "loading") {
		document.addEventListener("DOMContentLoaded", start);
	} else {
		start();
	}
})();
