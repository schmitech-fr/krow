// Tab indentation in the script textarea. That is the whole of it.
//
// There is no editor here and there deliberately will not be one: this product serves every asset
// from its own binary so that it works in an air-gapped cluster, and CodeMirror needs a bundler while
// Monaco is megabytes. What it has instead is server-side highlighting on every *read-only* view
// (internal/krow/ui/highlight.go) and this, which fixes the one thing that made the field unusable
// rather than merely plain: Tab moved focus to the next control, so a Python snippet could not be
// indented at all without pasting it from somewhere else.
//
// Everything below degrades to a plain textarea if it does not run. The field is a real <textarea>
// inside a real <form>, so a browser with JavaScript disabled loses indentation-by-Tab and nothing
// else — no value is computed here, and nothing is submitted from here.
(function () {
	'use strict';

	// Two spaces, not a tab character. YAML forbids tabs outright, Python's own style guide asks for
	// spaces, and a manifest generated from a snippet indented with tabs would be rejected by the
	// apiserver rather than by anything in this product — a confusing place to learn it.
	var INDENT = '  ';

	// Escape leaves the field, and that is an accessibility requirement rather than a nicety.
	// Capturing Tab inside a textarea traps keyboard-only navigation: without a documented way out,
	// somebody who does not use a mouse cannot reach the Save button. Escape then Tab is the way out,
	// and the field's own hint says so.
	function onKeyDown(e) {
		if (e.key === 'Escape') {
			e.target.blur();
			return;
		}
		if (e.key !== 'Tab' || e.altKey || e.ctrlKey || e.metaKey) {
			return;
		}

		var el = e.target;
		var start = el.selectionStart;
		var end = el.selectionEnd;
		var value = el.value;

		// A selection spanning lines indents or outdents the block, which is what makes this useful
		// for anything longer than one line. A caret indents at the caret.
		var multiline = start !== end && value.slice(start, end).indexOf('\n') !== -1;

		if (!multiline) {
			if (e.shiftKey) {
				// Outdent: remove up to INDENT.length spaces immediately before the caret, but only
				// spaces. Deleting whatever happened to be there would eat code.
				var lineStart = value.lastIndexOf('\n', start - 1) + 1;
				var prefix = value.slice(lineStart, start);
				var trimmed = prefix.replace(/ {1,2}$/, '');
				if (trimmed === prefix) {
					return; // nothing to remove; let Tab do its normal thing
				}
				e.preventDefault();
				setValue(el, value.slice(0, lineStart) + trimmed + value.slice(start),
					lineStart + trimmed.length, lineStart + trimmed.length);
				return;
			}
			e.preventDefault();
			setValue(el, value.slice(0, start) + INDENT + value.slice(end),
				start + INDENT.length, start + INDENT.length);
			return;
		}

		e.preventDefault();
		// Expand the selection to whole lines first, so indenting a partial selection does not insert
		// spaces into the middle of the first line.
		var blockStart = value.lastIndexOf('\n', start - 1) + 1;
		var blockEnd = value.indexOf('\n', end);
		if (blockEnd === -1) {
			blockEnd = value.length;
		}
		var lines = value.slice(blockStart, blockEnd).split('\n');
		var changed = 0;
		for (var i = 0; i < lines.length; i++) {
			if (e.shiftKey) {
				var out = lines[i].replace(/^ {1,2}/, '');
				changed += lines[i].length - out.length;
				lines[i] = out;
			} else if (lines[i] !== '') {
				// Blank lines are left alone: trailing whitespace on an empty line is noise in a diff
				// and some linters flag it.
				lines[i] = INDENT + lines[i];
				changed += INDENT.length;
			}
		}
		var block = lines.join('\n');
		setValue(el, value.slice(0, blockStart) + block + value.slice(blockEnd),
			blockStart, blockStart + block.length);
		if (changed === 0) {
			return;
		}
	}

	// setValue writes through the field and restores the selection, then tells the page it changed.
	//
	// The input event matters: htmx triggers on it elsewhere in this product, and a value changed by
	// script without one is a value the rest of the page never hears about. Assigning el.value
	// directly does not fire it.
	function setValue(el, value, selStart, selEnd) {
		el.value = value;
		el.selectionStart = selStart;
		el.selectionEnd = selEnd;
		el.dispatchEvent(new Event('input', { bubbles: true }));
	}

	function attach(root) {
		var fields = (root || document).querySelectorAll('textarea.codeedit');
		for (var i = 0; i < fields.length; i++) {
			if (!fields[i].dataset.indentReady) {
				fields[i].dataset.indentReady = '1';
				fields[i].addEventListener('keydown', onKeyDown);
			}
		}
	}

	document.addEventListener('DOMContentLoaded', function () { attach(document); });
	// htmx swaps fragments in, so a field can appear after load. The guard above makes re-attaching
	// idempotent rather than stacking a second listener on the same element.
	document.addEventListener('htmx:afterSwap', function (e) { attach(e.target); });
})();

// Two more affordances, both optional in the same way the tab handling is: with this file blocked the
// form is still a working form. That is the rule for everything in here.
(function () {
	'use strict';

	// ---------------------------------------------------------------------
	// The Kubernetes name, derived from the display name.
	//
	// One-way and one-shot. It stops the first time the name field is edited by hand, because a field
	// that kept rewriting itself under the cursor is worse than one you fill in yourself — and somebody
	// who wants `etl-nightly` for "Nightly ETL report" must be able to have it.
	//
	// It never runs on an existing definition: the markup only carries data-derive-from when the form is
	// new, because the name is immutable once the job is saved. Renaming it would orphan every object
	// already in the cluster under the old name.
	//
	// The slug rules mirror model.ValidateName rather than guessing: a DNS label is lowercase letters,
	// digits and dashes, no leading or trailing dash, and 52 characters at most so that every emitted
	// name fits Kubernetes' budget. Getting this wrong client-side would produce a value the server then
	// rejects, which is the worst of both.
	var MAX_NAME = 52;

	function slug(text) {
		return text
			.toLowerCase()
			.normalize('NFD')
			// Strip accents, so "Rapport quotidien" and "Rapport quotidién" give the same label rather
			// than one of them losing a letter.
			.replace(/[\u0300-\u036f]/g, '')
			.replace(/[^a-z0-9]+/g, '-')
			.replace(/^-+|-+$/g, '')
			.slice(0, MAX_NAME)
			.replace(/-+$/g, '');
	}

	function attachDerive(root) {
		var targets = (root || document).querySelectorAll('input[data-derive-from]');
		for (var i = 0; i < targets.length; i++) {
			var target = targets[i];
			if (target.dataset.deriveReady) {
				continue;
			}
			target.dataset.deriveReady = '1';

			var source = document.querySelector('[name="' + target.dataset.deriveFrom + '"]');
			if (!source) {
				continue;
			}
			// Already filled in — an error re-render, or a browser restoring the form — so the user's
			// value stands and nothing is derived over it.
			if (target.value !== '') {
				target.dataset.deriveStopped = '1';
			}
			bindDerive(source, target);
		}
	}

	function bindDerive(source, target) {
		// `deriving` distinguishes the event *we* fire from the one a person fires.
		//
		// The first version deleted the stop flag straight after dispatching, which worked — dispatchEvent
		// is synchronous — and read as an accident. An explicit guard says what is going on: the input
		// event below is announced to the page so htmx and anything else listening sees a change it did
		// not cause, and it must not be mistaken for the user taking the field over.
		var deriving = false;

		// Any deliberate edit stops it for good. `input` rather than `keydown`, so a paste counts.
		target.addEventListener('input', function () {
			if (deriving) {
				return;
			}
			target.dataset.deriveStopped = '1';
		});

		source.addEventListener('input', function () {
			if (target.dataset.deriveStopped) {
				return;
			}
			deriving = true;
			target.value = slug(source.value);
			target.dispatchEvent(new Event('input', { bubbles: true }));
			deriving = false;
		});
	}

	// ---------------------------------------------------------------------
	// Enter in the Scan hosts box must scan, not submit the credential form.
	//
	// `scan.hosts` is a plain text input inside the credential form, and the Scan button is
	// type="button" precisely so it cannot submit — which leaves the browser's implicit submission
	// to fire the form's real Save. On the *rotation* form every value field is optional, so that
	// deletes the Secret and writes a new one from whatever the boxes currently hold: typing a list
	// of hosts and pressing Enter destroyed the credential's known_hosts instead of scanning it,
	// and krow can never read back to show what happened.
	//
	// A delegated listener for the same reason as the one below: the input arrives through an htmx
	// swap whenever the type picker changes, so anything attached once would miss it. With this
	// script blocked the scan control does nothing anyway — it is the button's own mechanism — so
	// this adds no behaviour that only works with JavaScript on.
	document.addEventListener('keydown', function (e) {
		if (e.key !== 'Enter' || !e.target || e.target.name !== 'scan.hosts') {
			return;
		}
		e.preventDefault();
		var btn = e.target.form ? e.target.form.querySelector('[hx-post$="/credentials/keyscan"]') : null;
		if (btn) {
			btn.click();
		}
	});

	// Unsaved changes. Any edit marks the form (data-dirty: the save bar turns louder, see next_form.templ),
	// and leaving the page with a marked form asks first. Submitting clears the mark.
	function markDirty(el) {
		var form = el && el.closest ? el.closest('form[data-dirty-watch]') : null;
		if (form) { form.dataset.dirty = '1'; }
	}
	document.addEventListener('input', function (e) { markDirty(e.target); });
	document.addEventListener('change', function (e) { markDirty(e.target); });
	document.addEventListener('htmx:afterSwap', function (e) {
		// A row added through an Add button is a change; a fragment re-rendered on load is not, but
		// those are swapped by a select's change, which already marked the form.
		if (e.detail && e.detail.requestConfig && /\/form\/rows\//.test(e.detail.requestConfig.path || '')) { markDirty(e.target); }
	});
	document.addEventListener('submit', function (e) {
		if (e.target && e.target.dataset) { delete e.target.dataset.dirty; }
	}, true);
	// Discard is the one way out that means it.
	document.addEventListener('click', function (e) {
		var d = e.target && e.target.closest ? e.target.closest('[data-discard]') : null;
		var form = d && d.closest('form');
		if (form) { delete form.dataset.dirty; }
	}, true);
	window.addEventListener('beforeunload', function (e) {
		if (document.querySelector('form[data-dirty-watch][data-dirty]')) { e.preventDefault(); e.returnValue = ''; }
	});

	// Removing a repeatable row, saved or just added, and moving a survey question.
	//
	// The buttons are rendered by the server (nfRowX and nfMove in next_form.templ), shown only once
	// this script runs; this file supplies the clicks, through one delegated listener so a row swapped
	// in by htmx is covered without re-attaching anything. Nothing is submitted: a removed row is simply
	// not posted, so Save drops it, and the order posted is the order on the screen.
	document.addEventListener('click', function (e) {
		var t = e.target && e.target.closest ? e.target : null;
		if (!t) {
			return;
		}
		var x = t.closest('.xbtn');
		if (x) {
			var row = x.closest('.qcard') || x.closest('tr');
			if (row) {
				markDirty(row);
				row.remove();
			}
			return;
		}
		var mv = t.closest('.qmove');
		if (mv) {
			var card = mv.closest('.qcard');
			if (!card) {
				return;
			}
			if (mv.dataset.dir === 'up' && card.previousElementSibling) {
				card.parentNode.insertBefore(card, card.previousElementSibling);
			} else if (mv.dataset.dir === 'down' && card.nextElementSibling) {
				card.parentNode.insertBefore(card.nextElementSibling, card);
			}
			markDirty(card);
			mv.focus();
		}
	});

	// ---------------------------------------------------------------------
	// The inventory field follows the runtime.
	//
	// Only comfort: the server refuses an inventory on a runtime that takes none either way. What
	// this saves is the inverse confusion — a Hosts field under a Python runtime, inviting content
	// the save will then reject. With this script blocked the field is simply always visible.
	function syncInventoryVisibility() {
		var field = document.getElementById('inventory-field');
		var select = document.querySelector('select[name="runtimeRef"]');
		if (!field || !select) {
			return;
		}
		var custom = document.getElementById('rt-custom');
		var opt = select.options[select.selectedIndex];
		var supported = (opt && opt.dataset.inventory === '1') && !(custom && custom.checked);
		// Hidden, not removed: the value survives a runtime round-trip, so switching away and back
		// does not eat what was typed.
		field.style.display = supported ? '' : 'none';
		// The Ansible variables follow the same rule: an inventory-taking runtime is the Ansible one.
		document.querySelectorAll('[data-ansible-only]').forEach(function (el) {
			el.style.display = supported ? '' : 'none';
		});
	}

	document.addEventListener('change', function (e) {
		if (e.target && (e.target.name === 'runtimeRef' || e.target.name === 'runtimeKind')) {
			syncInventoryVisibility();
		}
	});

	function attach(root) {
		attachDerive(root);
		syncInventoryVisibility();
	}

	document.addEventListener('DOMContentLoaded', function () { attach(document); });
	document.addEventListener('htmx:afterSwap', function (e) { attach(e.target); });
})();

// The script field, made to behave like a code editor.
//
// **Why this is hand-written and not CodeMirror.** CodeMirror 6 needs a bundler, which this product does not
// have and should not grow. CodeMirror 5 does not — it is three static files and would have worked — but it
// is ~200 KB of minified JavaScript nobody in this repository can review, running on the page where a person
// pastes the code a cluster will execute. Vendoring it is a trust decision with no way to check the thing
// being trusted, and the reasoning that made the runtime logos ship as validated path geometry rather than as
// fetched SVG documents applies here with more at stake.
//
// So: line numbers, indentation that follows the language, and bracket pairing. What is deliberately absent
// is colouring *while typing*, which is the one thing a textarea genuinely cannot do — the technique is a
// highlighted <pre> behind a transparent field, and it breaks on scroll sync, on IME input, and differently
// in every browser. Colour arrives on the read-only views instead, server-side, where it is exact.
//
// Everything here degrades: with this file blocked the field is a plain textarea in a plain form, and the only
// thing lost is comfort.
(function () {
	'use strict';

	var INDENT = '  ';
	// A line ending in one of these opens a block, so the next line indents. Python's colon and the
	// brace/bracket families cover every runtime in the catalog; a language that disagrees loses the
	// convenience and nothing else.
	var OPENS = /[:{[(]\s*$/;
	var PAIRS = { '(': ')', '[': ']', '{': '}', '"': '"', "'": "'", '`': '`' };
	var CLOSERS = ')]}"\'`';
	var QUOTES = '"\'`';

	function decorate(field) {
		if (field.dataset.gutterReady) {
			return;
		}
		field.dataset.gutterReady = '1';

		// The wrapper and the gutter are built here rather than rendered by the server, because a gutter that
		// never got its numbers would be a permanent empty column.
		var wrap = document.createElement('div');
		// Both skins: the classic one styles .codewrap and .gutter, the modern one the utilities after
		// them (codeWrapClass and codeGutterClass in next_form.go, where the Tailwind scanner sees them).
		wrap.className = 'codewrap flex overflow-hidden rounded-lg border border-line bg-surface focus-within:border-accent [&>textarea]:flex-1 [&>textarea]:rounded-none [&>textarea]:border-0 [&>textarea]:focus-visible:outline-0';
		var gutter = document.createElement('div');
		gutter.className = 'gutter select-none overflow-hidden border-r border-line bg-surface-2 px-2 py-2 text-right font-mono text-[12.5px] leading-5 text-ink-3 [&>span]:block';
		gutter.setAttribute('aria-hidden', 'true');

		field.parentNode.insertBefore(wrap, field);
		wrap.appendChild(gutter);
		wrap.appendChild(field);

		function renderGutter() {
			var count = field.value.split('\n').length;
			// Rebuilt only when the count changes: a keystroke on line 400 of a 400-line file should not
			// recreate 400 nodes.
			if (gutter.childElementCount === count) {
				return;
			}
			var html = '';
			for (var i = 1; i <= count; i++) {
				html += '<span>' + i + '</span>';
			}
			gutter.innerHTML = html;
		}

		function syncScroll() {
			// Vertically with the text and never horizontally, which is what keeps the numbers in place
			// while a long line scrolls past.
			gutter.scrollTop = field.scrollTop;
		}

		field.addEventListener('input', renderGutter);
		field.addEventListener('scroll', syncScroll);
		field.addEventListener('keydown', onKey);
		renderGutter();
		syncScroll();
	}

	// onKey handles the two things that make an editor feel like one: an Enter that keeps your place, and a
	// bracket that closes itself. Tab is handled by the first block in this file.
	function onKey(e) {
		var el = e.target;
		if (e.ctrlKey || e.metaKey || e.altKey) {
			return;
		}

		if (e.key === 'Enter') {
			var start = el.selectionStart;
			var value = el.value;
			var lineStart = value.lastIndexOf('\n', start - 1) + 1;
			var line = value.slice(lineStart, start);
			var lead = (line.match(/^[ \t]*/) || [''])[0];
			if (OPENS.test(line)) {
				lead += INDENT;
			}
			e.preventDefault();
			replace(el, start, el.selectionEnd, '\n' + lead);
			return;
		}

		// Typing a closer that is already the next character walks over it instead of inserting a second
		// one — the behaviour that makes auto-pairing tolerable rather than infuriating.
		if (CLOSERS.indexOf(e.key) !== -1 && el.selectionStart === el.selectionEnd &&
			el.value.charAt(el.selectionStart) === e.key) {
			e.preventDefault();
			el.selectionStart = el.selectionEnd = el.selectionStart + 1;
			return;
		}

		var close = PAIRS[e.key];
		if (!close) {
			return;
		}
		var from = el.selectionStart;
		var to = el.selectionEnd;
		if (from !== to) {
			// A selection is wrapped rather than replaced: selecting a word and pressing a quote should
			// quote it, which is the one case where this saves real work.
			e.preventDefault();
			var chosen = el.value.slice(from, to);
			replace(el, from, to, e.key + chosen + close);
			el.selectionStart = from + 1;
			el.selectionEnd = to + 1;
			return;
		}
		// A quote is only paired at a boundary. Inside a word — the apostrophe in a contraction — pairing it
		// produces a second quote nobody wanted, which is worse than no help at all.
		if (QUOTES.indexOf(e.key) !== -1 && /[\w"'`]/.test(el.value.charAt(from - 1))) {
			return;
		}
		e.preventDefault();
		replace(el, from, to, e.key + close);
		el.selectionStart = el.selectionEnd = from + 1;
	}

	// replace edits through the field and announces it, so htmx and the gutter both hear about it. Assigning
	// .value fires nothing by itself.
	function replace(el, from, to, text) {
		var value = el.value;
		el.value = value.slice(0, from) + text + value.slice(to);
		el.selectionStart = el.selectionEnd = from + text.length;
		el.dispatchEvent(new Event('input', { bubbles: true }));
	}

	function attach(root) {
		var fields = (root || document).querySelectorAll('textarea.codeedit');
		for (var i = 0; i < fields.length; i++) {
			decorate(fields[i]);
		}
	}

	document.addEventListener('DOMContentLoaded', function () { attach(document); });
	document.addEventListener('htmx:afterSwap', function (e) { attach(e.target); });
})();

// There is no help switch to remember any more.
//
// A block here restored a global "Show help" checkbox from localStorage. The switch is gone — help is
// a per-item <details> now, see templ info() — and nothing replaces this: an open disclosure is a
// glance rather than a setting, and remembering which of forty dots somebody once opened would put
// state in the browser that no screen would ever show them how to clear.

// "Insert an example" — fills an empty code or inventory field with what the selected runtime says a
// starting point looks like.
//
// The text comes from a <template> the server renders next to the field, per runtime, so this file
// carries no examples and adding a runtime stays a YAML file. The button is rendered hidden and
// unhidden here: with JavaScript off it must not appear at all, because a visible control that does
// nothing is exactly the bug the (i) dot was.
//
// It fills the field rather than showing a placeholder, and that is the point. A placeholder vanishes
// on the first keystroke — precisely when you want to look at the example — and six lines of grey
// text in a five-row textarea is unreadable. In the field it can be read, edited and kept.
(function () {
	'use strict';

	function wire(root) {
		var buttons = (root || document).querySelectorAll('button[data-example-for]');
		for (var i = 0; i < buttons.length; i++) {
			decorate(buttons[i]);
		}
	}

	// decorate does two different things, and keeping them apart is the fix for a bug that survived
	// the first version: the listener is attached once, and the *visibility* is recomputed on every
	// call.
	//
	// The buttons outlive the runtime-extras fragment — they sit beside their fields, the templates do
	// not — so a runtime change replaces the examples underneath a button that is already wired. The
	// first version captured the text in the closure at wiring time and then refused to re-wire, so
	// switching from Ansible to Go inserted a playbook into a Go field. Nothing is captured now; the
	// click resolves the template that is there at that moment.
	function decorate(button) {
		var field = document.getElementById(button.dataset.exampleFor);
		if (!field) {
			return;
		}
		// Hidden when this runtime declares no example, which is most of them, and re-evaluated on
		// every swap so the button appears and disappears with the runtime.
		button.hidden = !exampleFor(button).trim();

		if (button.dataset.wired === '1') {
			return;
		}
		button.dataset.wired = '1';
		button.addEventListener('click', function () {
			var text = exampleFor(button);
			// Only into an empty field. The button is for starting, never for discarding work — and an
			// undo nobody expects is worse than a button that declines.
			if (!text.trim() || field.value.trim() !== '') {
				return;
			}
			// A YAML block scalar in the descriptor starts with a newline after `|`; drop it so the
			// first line of the example is the first line of the field.
			field.value = text.replace(/^\n/, '');
			field.dispatchEvent(new Event('input', { bubbles: true }));
			field.focus();
		});
	}

	// exampleFor reads the template the button points at, as it is right now.
	//
	// A <template>'s children live in its .content DocumentFragment, not in the light DOM, so its own
	// textContent is always the empty string. Reading it directly is the other half of the bug above:
	// the button appeared, was wired, and inserted nothing at all.
	function exampleFor(button) {
		var source = document.getElementById(button.dataset.exampleFrom);
		if (!source) {
			return '';
		}
		if (source.content) {
			return source.content.textContent || '';
		}
		return source.textContent || '';
	}

	document.addEventListener('DOMContentLoaded', function () { wire(document); });
	// The examples live inside the runtime-extras fragment, which is replaced when the runtime picker
	// changes — so the buttons have to be re-wired against the new <template> elements.
	document.addEventListener('htmx:afterSwap', function () { wire(document); });
})();
