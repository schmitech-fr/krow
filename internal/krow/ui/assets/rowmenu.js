// Row menus in the modern skin: a table row opens its object on click, and its actions — the same
// list the ⋯ button at the end of the row opens — come up on a right-click at the pointer.
//
// Enhancement only. Without this script the ⋯ menu is a <details> and still opens, every action in
// it is an ordinary link or POST form (so confirm.js asks before a destructive one, as everywhere),
// and the row's name is a link. Shift + right-click keeps the browser's own menu.
(function () {
	'use strict';

	function panel(d) { return d.querySelector('[data-rowmenu-panel]'); }

	function reset(d) {
		var p = panel(d);
		if (p) { p.style.position = ''; p.style.left = ''; p.style.top = ''; p.style.right = ''; }
	}

	function closeAll(except) {
		document.querySelectorAll('details[data-rowmenu][open]').forEach(function (d) {
			if (d !== except) { d.open = false; reset(d); }
		});
	}

	// Edit dialogs (formDialog in next_kit.templ): opened by a ⋯ entry or by a click on a row carrying
	// data-row-dialog, closed by their close buttons, the backdrop or Escape.
	function openDialog(id) {
		var d = document.getElementById(id);
		if (d && d.showModal && !d.open) { closeAll(null); d.showModal(); }
	}
	document.addEventListener('click', function (e) {
		var o = e.target.closest('[data-dialog-open]');
		if (o) { e.preventDefault(); openDialog(o.dataset.dialogOpen); return; }
		var c = e.target.closest('[data-dialog-close]');
		if (c && c.closest('dialog')) { c.closest('dialog').close(); return; }
		if (e.target.tagName === 'DIALOG' && e.target.querySelector('[data-dialog-close]')) { e.target.close(); return; }
		var r = e.target.closest('[data-row-dialog]');
		if (r && e.button === 0 && !e.target.closest('a, button, input, select, textarea, label, summary, form, details')) {
			openDialog(r.dataset.rowDialog);
		}
	});

	document.addEventListener('click', function (e) {
		var menu = e.target.closest('details[data-rowmenu]');
		closeAll(menu);
		if (menu || e.defaultPrevented || e.button !== 0) { return; }
		var row = e.target.closest('[data-href]');
		if (!row) { return; }
		// A control inside the row keeps its own meaning, and so does a text selection in progress.
		if (e.target.closest('a, button, input, select, textarea, label, summary, form')) { return; }
		if (String(window.getSelection ? window.getSelection() : '') !== '') { return; }
		if (e.metaKey || e.ctrlKey) { window.open(row.dataset.href, '_blank'); return; }
		window.location.href = row.dataset.href;
	});

	document.addEventListener('contextmenu', function (e) {
		if (e.shiftKey) { return; }
		var row = e.target.closest('[data-href]');
		var menu = row && row.querySelector('details[data-rowmenu]');
		if (!menu) { return; }
		e.preventDefault();
		closeAll(menu);
		menu.open = true;
		var p = panel(menu);
		p.style.position = 'fixed';
		p.style.right = 'auto';
		p.style.left = Math.max(8, Math.min(e.clientX, window.innerWidth - p.offsetWidth - 8)) + 'px';
		p.style.top = Math.max(8, Math.min(e.clientY, window.innerHeight - p.offsetHeight - 8)) + 'px';
	});

	document.addEventListener('keydown', function (e) {
		if (e.key === 'Escape') { closeAll(null); }
	});
	window.addEventListener('scroll', function () { closeAll(null); }, { passive: true });
})();
