// The launch dialog of the modern skin. Enhancement only.
//
// A Launch link carries hx-get, hx-target="#launch-body" and hx-select="#launch-form": htmx fetches the
// ordinary launch page, keeps its form, and puts it in the <dialog>; this script shows the dialog once
// the form is there. The form inside is a plain form posting to /jobs/{name}/launch, so the browser
// follows the redirect itself — nothing here submits anything.
//
// Without script, or when the fetch fails or returns no form (a refusal, a session that ended), the
// link is followed and the full launch page opens: that page is a complete launch screen.
(function () {
	'use strict';

	function dialog() { return document.getElementById('launch-dialog'); }
	function body() { return document.getElementById('launch-body'); }

	// A ⋯ menu that was opened (or opened at the pointer) must not stay open behind the dialog.
	function closeMenus() {
		document.querySelectorAll('details[data-rowmenu][open]').forEach(function (d) {
			d.open = false;
			var p = d.querySelector('[data-rowmenu-panel]');
			if (p) { p.style.position = ''; p.style.left = ''; p.style.top = ''; p.style.right = ''; }
		});
	}

	function follow(e) {
		var el = e.detail && e.detail.elt;
		if (el && el.matches && el.matches('[data-launch]') && el.href) { window.location.href = el.href; }
	}

	document.body.addEventListener('htmx:afterSwap', function (e) {
		var t = e.detail && e.detail.target;
		if (!t || t.id !== 'launch-body') { return; }
		var dlg = dialog();
		if (!body().querySelector('form')) { follow(e); return; }
		closeMenus();
		if (dlg && !dlg.open && dlg.showModal) { dlg.showModal(); }
	});
	document.body.addEventListener('htmx:responseError', follow);
	document.body.addEventListener('htmx:sendError', follow);

	document.addEventListener('click', function (e) {
		var dlg = dialog();
		if (!dlg || !dlg.open) { return; }
		// A click on the backdrop lands on the dialog element itself, not on its content.
		if (e.target === dlg || e.target.closest('[data-launch-close]')) {
			e.preventDefault();
			dlg.close();
		}
	});
	// An emptied body, so a reopened dialog never flashes the previous template's form.
	document.addEventListener('close', function (e) {
		if (e.target && e.target.id === 'launch-dialog' && body()) { body().innerHTML = ''; }
	}, true);
})();
