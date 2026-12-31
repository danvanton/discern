// The review page's extras: "Tick all" ticks the ones TheDiscDB names, less
// those that repeat another title's video (the server marks them), and the
// line above the Rip button counts the ticked ones, which are folded away
// below it. Without this script the button isn't shown, and extras are ticked
// one by one.
(function () {
  var form = document.querySelector("form.review");
  if (!form) {
    return;
  }
  var all = form.querySelector("button[data-tick-extras]");
  var count = form.querySelector("[data-extras-count]");

  function sync() {
    var n = form.querySelectorAll('input[name="extra"]:checked').length;
    if (count) {
      count.textContent = n === 0 ? "" : n === 1 ? "With 1 extra, ripped after the film." : "With " + n + " extras, ripped after the film.";
    }
  }

  if (all) {
    all.hidden = false;
    all.addEventListener("click", function () {
      form.querySelectorAll('input[name="extra"][data-named]').forEach(function (box) { box.checked = true; });
      // One event for them all: cuts.js carries them along to a movie search.
      form.dispatchEvent(new Event("change", { bubbles: true }));
    });
  }
  form.addEventListener("change", sync);
  // The browser's back button can bring back what was ticked.
  window.addEventListener("pageshow", sync);
  sync();
})();
