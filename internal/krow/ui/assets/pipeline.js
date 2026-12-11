// The pipeline block: remembers whether it is folded, and turns a tile into a filter on the output.
//
// Nothing selected is the whole output. A step's tile (data-filter) hides every other section; a stage's
// or a task's (data-log) hides them all and fetches its lines into #pipeline-log. Clicking the selected
// tile again steps back — a task to its stage, anything else to the whole output — as does the panel's
// close button. A stage's task list is open while the stage or one of its tasks is selected.
//
// A selection brings what it shows to the top of the screen. The output's scroll box is at most a screen
// tall, so it then fits whole: without this it started below the tiles and its end was off screen, and
// reaching it meant scrolling the page first and the box second.
//
// A run that did not succeed opens on where it stopped: #pipeline-tiles names that tile in data-focus,
// and it is selected once, on load — never again after a poll, nor over a person's own choice. A host's
// tile (data-log, no stage) shows that host's lines across every task.
//
// The live page's poll replaces the tiles every few seconds; the selection is kept by key and put back
// after each swap, without fetching again. Storage can be refused (a private window, blocked site data),
// and the block then simply opens unfolded.
(function () {
  var KEY = "krow.pipeline";
  var block = document.getElementById("pipeline");
  if (block) {
    try {
      if (localStorage.getItem(KEY) === "closed") block.open = false;
    } catch (e) {}
    block.addEventListener("toggle", function () {
      try {
        localStorage.setItem(KEY, block.open ? "open" : "closed");
      } catch (e) {}
    });
  }

  var selected = null; // the selected tile's data-key

  function tileByKey(key) {
    if (!key) return null;
    var tiles = document.querySelectorAll("[data-tile]");
    for (var i = 0; i < tiles.length; i++) if (tiles[i].dataset.key === key) return tiles[i];
    return null;
  }

  // mark draws the selection: the pressed tile, and the open task list.
  function mark() {
    var tile = tileByKey(selected);
    var stage = tile ? tile.dataset.stage || "" : "";
    document.querySelectorAll("[data-tile]").forEach(function (t) {
      t.setAttribute("aria-pressed", t.dataset.key === selected ? "true" : "false");
    });
    var lists = document.querySelectorAll("[data-stage-tasks]");
    if (lists.length > 1) {
      lists.forEach(function (l) {
        l.hidden = l.dataset.stageTasks !== stage;
      });
    }
  }

  function reveal(el) {
    if (!el) return;
    var top = el.getBoundingClientRect().top;
    if (top >= 0 && top < 80) return;
    el.scrollIntoView({ behavior: "smooth", block: "start" });
  }

  function select(tile) {
    selected = tile ? tile.dataset.key : null;
    mark();
    var panel = document.getElementById("pipeline-log");
    var filter = tile ? tile.dataset.filter || "" : "";
    var log = tile ? tile.dataset.log || "" : "";
    document.querySelectorAll("[data-section]").forEach(function (s) {
      s.hidden = log !== "" || (filter !== "" && s.dataset.section !== filter);
    });
    if (!panel) return;
    if (log === "") {
      panel.innerHTML = "";
      if (filter !== "") reveal(document.querySelector('[data-section="' + CSS.escape(filter) + '"]'));
      return;
    }
    if (window.htmx) window.htmx.ajax("GET", log, { target: panel, swap: "innerHTML" });
  }

  document.addEventListener("click", function (ev) {
    if (ev.target.closest("[data-close-log]")) {
      select(null);
      return;
    }
    var tile = ev.target.closest("[data-tile]");
    if (!tile) return;
    if (tile.dataset.key !== selected) {
      select(tile);
      return;
    }
    var stage = tile.dataset.stage;
    select(stage && stage !== tile.dataset.key ? tileByKey(stage) : null);
  });

  var tiles = document.getElementById("pipeline-tiles");
  if (tiles && tiles.dataset.focus) select(tileByKey(tiles.dataset.focus));

  document.addEventListener("htmx:afterSwap", function (ev) {
    if (!ev.target) return;
    if (ev.target.id === "pipeline-log") reveal(ev.target);
    else mark();
  });
})();
