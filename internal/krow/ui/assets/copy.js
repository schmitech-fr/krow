// Copy buttons (templ copyable). One delegated listener, so fragments swapped in by htmx work too.
document.addEventListener("click", async (ev) => {
	const btn = ev.target.closest("button.copybtn");
	if (!btn) return;
	try {
		await navigator.clipboard.writeText(btn.dataset.copy);
		// innerHTML and not textContent: the modern skin's button is an icon, and restoring the text
		// alone would leave it empty after the first copy.
		const label = btn.innerHTML;
		btn.textContent = "Copied";
		setTimeout(() => { btn.innerHTML = label; }, 1200);
	} catch (_) {
		// No clipboard (plain HTTP, old browser): select the text instead, so Ctrl+C still works.
		const text = btn.previousElementSibling;
		const range = document.createRange();
		range.selectNodeContents(text);
		const sel = window.getSelection();
		sel.removeAllRanges();
		sel.addRange(range);
	}
});
