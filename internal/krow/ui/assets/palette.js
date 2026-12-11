// The ⌘K palette (Ctrl+K elsewhere, or "/" outside a field): go to a screen, or search the
// templates and the jobs by name. No API behind it: the screens are the sidebar's own links, and
// a search is the list screens' existing name filter (/jobs?name=, /executions?name=), so the
// palette can offer nothing the reader could not reach. The markup is in NextLayout (#palette).
(function () {
	'use strict';
	var dlg, q, list, tpl, items = [], sel = 0;

	function links() {
		var out = [];
		document.querySelectorAll('aside nav a[href]').forEach(function (a) {
			out.push({ label: a.textContent.trim(), href: a.getAttribute('href'), kind: 'Screen' });
		});
		return out;
	}
	function render() {
		var text = q.value.trim(), low = text.toLowerCase();
		items = links().filter(function (l) { return !low || l.label.toLowerCase().indexOf(low) >= 0; });
		if (text) {
			var e = encodeURIComponent(text);
			items.push({ label: text, href: '/jobs?name=' + e, kind: 'Templates' });
			items.push({ label: text, href: '/executions?name=' + e, kind: 'Jobs' });
		}
		sel = Math.min(sel, Math.max(items.length - 1, 0));
		list.textContent = '';
		items.forEach(function (it, i) {
			var li = tpl.content.firstElementChild.cloneNode(true);
			var a = li.querySelector('a');
			a.href = it.href;
			a.querySelector('[data-label]').textContent = it.label;
			a.querySelector('[data-kind]').textContent = it.kind;
			a.setAttribute('aria-selected', i === sel ? 'true' : 'false');
			list.appendChild(li);
		});
	}
	function open() {
		if (!dlg || dlg.open) { return; }
		q.value = ''; sel = 0; render();
		dlg.showModal(); q.focus();
	}
	function go() { if (items[sel]) { window.location.href = items[sel].href; } }

	document.addEventListener('DOMContentLoaded', function () {
		dlg = document.getElementById('palette');
		if (!dlg) { return; }
		q = document.getElementById('palette-q');
		list = document.getElementById('palette-list');
		tpl = document.getElementById('palette-item');
		q.addEventListener('input', function () { sel = 0; render(); });
		q.addEventListener('keydown', function (e) {
			if (e.key === 'ArrowDown') { sel = Math.min(sel + 1, items.length - 1); render(); e.preventDefault(); }
			if (e.key === 'ArrowUp') { sel = Math.max(sel - 1, 0); render(); e.preventDefault(); }
			if (e.key === 'Enter') { go(); e.preventDefault(); }
		});
		dlg.addEventListener('click', function (e) { if (e.target === dlg) { dlg.close(); } });
		document.querySelectorAll('[data-palette-open]').forEach(function (b) {
			b.addEventListener('click', open);
		});
	});
	document.addEventListener('keydown', function (e) {
		var inField = /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName) || e.target.isContentEditable;
		if ((e.key === 'k' || e.key === 'K') && (e.metaKey || e.ctrlKey)) { e.preventDefault(); open(); }
		else if (e.key === '/' && !inField) { e.preventDefault(); open(); }
	});
})();
