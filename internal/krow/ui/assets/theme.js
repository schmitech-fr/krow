// Light, dark, or the OS's choice. A button in the sidebar cycles the three; the choice is a cookie
// (krow_theme) so it follows the browser across pages, and this script sets data-theme on <html>
// before the page is painted. theme.css keys the dark tokens on that attribute, and on the OS
// preference when the attribute is absent, so with the script blocked the OS decides.
(function () {
	'use strict';
	var root = document.documentElement;
	var ORDER = ['system', 'light', 'dark'];

	function read() {
		var m = document.cookie.match(/(?:^|;\s*)krow_theme=(light|dark)/);
		return m ? m[1] : 'system';
	}
	function apply(t) {
		if (t === 'system') { root.removeAttribute('data-theme'); } else { root.setAttribute('data-theme', t); }
		document.querySelectorAll('[data-theme-toggle]').forEach(function (b) {
			b.setAttribute('data-mode', t);
			b.title = 'Theme: ' + t;
		});
	}

	apply(read());
	document.addEventListener('DOMContentLoaded', function () { apply(read()); });
	document.addEventListener('click', function (e) {
		var b = e.target.closest('[data-theme-toggle]');
		if (!b) { return; }
		var next = ORDER[(ORDER.indexOf(read()) + 1) % ORDER.length];
		document.cookie = next === 'system'
			? 'krow_theme=; path=/; max-age=0; samesite=lax'
			: 'krow_theme=' + next + '; path=/; max-age=31536000; samesite=lax';
		apply(next);
	});
})();
