// The confirmation, as a dialog over the page instead of a page of its own.
//
// Before a form posts, the same body goes to the same address with X-Krow-Confirm: probe. The server
// never acts on a probe (see askFirst in guard.go and confirmByName in confirm.go): it answers with
// the question, as JSON, when the route asks before it acts, and with 204 when it does not. On 204 the
// form is submitted as it would have been. On a question, a <dialog> asks it; confirming adds the
// token, or the typed name for a delete, and submits the form for real — which the server checks
// exactly as it checks the page this replaces.
//
// Everything degrades to that page. JavaScript off, the probe failing, a response that is neither of
// the two: the form is submitted untouched, and the server asks on its own interstitial. So nothing here
// is a boundary — it is the same question, shown where the click was.
(function () {
	'use strict';

	function skip(form) {
		return form.method.toLowerCase() !== 'post' ||
			form.dataset.krowConfirmed === '1' ||
			form.hasAttribute('hx-post') ||
			form.enctype === 'multipart/form-data' ||
			form.querySelector('input[name="confirm_token"], input[name="confirm_name"]');
	}

	function submit(form, submitter, extra) {
		Object.keys(extra || {}).forEach(function (name) {
			var input = document.createElement('input');
			input.type = 'hidden';
			input.name = name;
			input.value = extra[name];
			form.appendChild(input);
		});
		form.dataset.krowConfirmed = '1';
		// requestSubmit keeps the button that was pressed — "Make it on-demand only" is a submit button
		// with a value, and form.submit() would drop it.
		if (form.requestSubmit) {
			form.requestSubmit(submitter && submitter.form === form ? submitter : undefined);
		} else {
			form.submit();
		}
	}

	// The dialog is a <template> in the page layout (confirmDialog in next_kit.templ), so its look is
	// the kit's and lives where Tailwind reads it. A page without it — one rendered outside the layout —
	// falls back to the server's own confirmation page, as when this script is off.
	function ask(form, submitter, q) {
		var tpl = document.getElementById('confirm-dialog');
		if (!tpl) { submit(form, submitter); return; }
		var dialog = tpl.content.firstElementChild.cloneNode(true);
		dialog.querySelector('[data-question]').textContent = q.question;
		var info = dialog.querySelector('[data-consequence]');
		if (q.consequence) { info.title = q.consequence; info.setAttribute('aria-label', q.consequence); } else { info.remove(); }
		var go = dialog.querySelector('[data-go="' + (q.name ? 'danger' : 'primary') + '"]');
		dialog.querySelector('[data-go="' + (q.name ? 'primary' : 'danger') + '"]').remove();
		go.textContent = q.action || 'Confirm';
		var cancel = dialog.querySelector('[data-cancel]');
		var typedLabel = dialog.querySelector('[data-typed]');
		var typed;
		if (q.name) {
			dialog.querySelector('[data-name]').textContent = q.name;
			typed = typedLabel.querySelector('input');
		} else {
			typedLabel.remove();
		}
		document.body.appendChild(dialog);

		function close() { dialog.close(); dialog.remove(); }
		cancel.addEventListener('click', close);
		dialog.addEventListener('cancel', function () { dialog.remove(); });
		// A click on the backdrop lands on the dialog itself: leave, as Escape does.
		dialog.addEventListener('click', function (e) { if (e.target === dialog) { close(); } });
		if (typed) {
			go.disabled = true;
			typed.addEventListener('input', function () { go.disabled = typed.value !== q.name; });
			typed.addEventListener('keydown', function (e) {
				if (e.key === 'Enter') { e.preventDefault(); if (!go.disabled) { go.click(); } }
			});
		}
		go.addEventListener('click', function () {
			var extra = q.name ? { confirm_name: typed.value } : { confirm_token: q.token };
			close();
			submit(form, submitter, extra);
		});
		dialog.showModal();
		(typed || go).focus();
	}

	document.addEventListener('submit', function (e) {
		var form = e.target;
		if (!(form instanceof HTMLFormElement) || skip(form)) {
			return;
		}
		e.preventDefault();
		var submitter = e.submitter;
		var body = new FormData(form);
		if (submitter && submitter.name) {
			body.append(submitter.name, submitter.value);
		}
		fetch(form.action, {
			method: 'POST',
			body: new URLSearchParams(body),
			headers: { 'X-Krow-Confirm': 'probe' },
			credentials: 'same-origin',
			redirect: 'manual'
		}).then(function (res) {
			var json = (res.headers.get('content-type') || '').indexOf('application/json') === 0;
			if (res.status === 200 && json) {
				return res.json().then(function (q) { ask(form, submitter, q); });
			}
			// 204 — nothing to ask — and anything unexpected: submit as if this script did not exist,
			// and let the server answer.
			submit(form, submitter);
		}).catch(function () { submit(form, submitter); });
	});
})();
