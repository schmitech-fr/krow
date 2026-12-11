// The "Wrap" switch on a job's output: long lines wrap by default, and a reader who prefers one
// line per line with a horizontal scrollbar turns it off once — the choice is remembered in this
// browser only (it is a reading preference, not something the server needs to know).
//
// The switch only toggles an attribute on <html>; the styles that follow it are utilities on the
// output itself, so with this script blocked the output simply wraps and the switch stays hidden.
(function () {
	'use strict';
	var KEY = 'krow-output-wrap';
	var root = document.documentElement;

	function stored() {
		try { return window.localStorage.getItem(KEY) !== 'off'; } catch (_) { return true; }
	}
	function apply(on) {
		if (on) { root.removeAttribute('data-nowrap'); } else { root.setAttribute('data-nowrap', ''); }
		document.querySelectorAll('input[data-wrap-toggle]').forEach(function (box) { box.checked = on; });
	}

	root.setAttribute('data-js', '');
	apply(stored());
	document.addEventListener('DOMContentLoaded', function () { apply(stored()); });
	document.addEventListener('change', function (e) {
		if (!e.target.matches('input[data-wrap-toggle]')) { return; }
		try { window.localStorage.setItem(KEY, e.target.checked ? 'on' : 'off'); } catch (_) { /* private mode */ }
		apply(e.target.checked);
	});
})();
