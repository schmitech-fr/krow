// The live output pane: an EventSource, appended to a <pre>.
//
// EventSource rather than fetch-and-read-the-body, for one reason worth stating: reconnection. A browser
// reconnects an EventSource by itself when the connection drops, with backoff, and a job that runs for ten
// minutes across a proxy that recycles connections needs that. Hand-rolling it over fetch means
// reimplementing the retry the platform already has.
//
// Nothing here is load-bearing. With this file blocked the page says so and links to the definition; with it
// running, the run is *still* unaffected — the stream is a window and closing it changes nothing about the
// pod. That is the property the server side is built around and this side must not quietly violate by, say,
// posting something back.
(function () {
	'use strict';

	// Enough lines to be useful and few enough that a chatty job does not grow the DOM without bound. A job
	// printing a megabyte would otherwise make the tab unresponsive, which reads as krow hanging.
	var MAX_LINES = 2000;

	function start() {
		var status = document.getElementById('live-status');
		var output = document.getElementById('live-output');
		if (!status || !output || !status.dataset.stream) {
			return;
		}

		// The placeholder says "JavaScript is blocked". It is not, so it goes.
		output.textContent = '';

		var source = new EventSource(status.dataset.stream);
		var lines = 0;

		function say(text, kind) {
			status.textContent = text;
			status.className = kind ? 'sub ' + kind : 'sub';
		}

		function append(text) {
			output.appendChild(document.createTextNode(text + '\n'));
			lines++;
			if (lines > MAX_LINES) {
				// Drop from the front. The archive keeps the whole thing, so trimming the live view loses
				// nothing that is not recoverable a moment later on the definition's page.
				output.removeChild(output.firstChild);
				lines--;
			}
			// Only follow the tail if the reader is already at it: scrolling up to read something and being
			// yanked back down on the next line is the worst behaviour a log pane can have.
			if (atBottom) {
				output.scrollTop = output.scrollHeight;
			}
		}

		var atBottom = true;
		output.addEventListener('scroll', function () {
			atBottom = output.scrollHeight - output.scrollTop - output.clientHeight < 24;
		});

		source.addEventListener('line', function (e) { append(e.data); });

		source.addEventListener('status', function (e) { say(e.data); });

		source.addEventListener('error', function (e) {
			// A server-sent `error` *event* — a named event carrying a message, not a transport failure.
			// Distinguished from the latter below, because the two need opposite responses: this one is
			// final and that one should be retried by the browser.
			if (e.data) {
				say(e.data, 'bad');
				source.close();
			}
		});

		source.addEventListener('done', function (e) {
			say(e.data || 'finished');
			// The run is over, so the control that stops it goes. Only on `done`, which the server sends
			// once the job has actually finished — never on a transport drop, where the run is still going
			// and removing its Stop would take away a working control because a proxy hiccuped.
			//
			// Removed rather than disabled: a greyed-out button is a claim that it might come back, and
			// this one cannot. The page still renders without it when the run had already finished before
			// the page loaded, which is the server's half of the same rule.
			var cancel = document.getElementById('live-cancel');
			if (cancel) {
				cancel.remove();
			}
			// Closed deliberately, so the browser does not reconnect to a pod the TTL controller is about to
			// delete. From here the archive is the authority.
			source.close();
			// The run's address does not change when it ends: the same URL renders the archived record once
			// the watcher has written it. Reload once to get it; if the record is not there yet, the
			// reloaded page arrives with data-reload="no" and says so instead of reloading in a loop.
			if (status.dataset.reload === 'yes') {
				setTimeout(function () {
					var u = new URL(window.location.href);
					u.searchParams.set('after', '1');
					window.location.replace(u.toString());
				}, 2500);
			} else if (status.dataset.reload === 'no') {
				say((e.data || 'finished') + ' — the record appears here once the watcher has archived it; reload in a moment');
			}
		});

		source.onerror = function () {
			// The transport dropped. Left open: the browser reconnects on its own, which is the whole reason
			// this is an EventSource. Said out loud so a long silence does not read as a hang.
			if (source.readyState === EventSource.CLOSED) {
				say('the connection closed; the run is unaffected — reload to follow it again', 'bad');
				return;
			}
			say('reconnecting…');
		};

		// Closing the tab is the ordinary way this ends, and an explicit close means the server sees the
		// request context cancel now rather than when a timeout notices.
		window.addEventListener('pagehide', function () { source.close(); });
	}

	document.addEventListener('DOMContentLoaded', start);
})();
