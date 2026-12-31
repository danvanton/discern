// The review page's choice of title.
//
// Naming a cut picks it: typing in a cut's edition box selects that cut.
//
// Changing the movie keeps the choice: the movie search and its results are
// page loads of their own, outside the approve form, so the picked title,
// the editions and the ticked extras are added to their addresses. The server
// draws the page with them; nothing is saved until the rip is approved.
//
// Without this script the server still refuses an edition typed for a cut
// that isn't the picked one.
(function () {
  var form = document.querySelector("form.review");
  if (!form) {
    return;
  }

  // The picked title, if there is one yet, its edition, and the editions of the cuts shown side
  // by side: not every title's, a disc can have hundreds.
  function choice() {
    var picked = form.querySelector('input[name="title"]:checked');
    var fields = [];
    if (picked) {
      fields.push(["title", picked.value]);
    }
    form.querySelectorAll(".edition input").forEach(function (box) {
      if (box.closest(".cut") || (picked && box.name === "edition_" + picked.value)) {
        fields.push([box.name, box.value]);
      }
    });
    // The extras ticked, each with its name and kind.
    form.querySelectorAll('input[name="extra"]:checked').forEach(function (box) {
      fields.push(["extra", box.value]);
      ["extra_name_", "extra_kind_"].forEach(function (f) {
        fields.push([f + box.value, form.elements[f + box.value].value]);
      });
    });
    return fields;
  }

  function sync() {
    var fields = choice();
    document.querySelectorAll(".movie form").forEach(function (f) {
      f.querySelectorAll("input[data-carried]").forEach(function (i) { i.remove(); });
      fields.forEach(function (field) {
        var i = document.createElement("input");
        i.type = "hidden";
        i.name = field[0];
        i.value = field[1];
        i.setAttribute("data-carried", "");
        f.appendChild(i);
      });
    });
    document.querySelectorAll('.movie a[href^="/jobs/"]').forEach(function (a) {
      var url = new URL(a.href);
      Array.from(url.searchParams.keys()).forEach(function (k) {
        if (k === "title" || k.indexOf("edition_") === 0 || k.indexOf("extra") === 0) {
          url.searchParams.delete(k);
        }
      });
      fields.forEach(function (field) { url.searchParams.append(field[0], field[1]); });
      a.setAttribute("href", url.pathname + url.search);
    });
  }

  form.addEventListener("input", function (e) {
    var cut = e.target.closest(".cut");
    // Emptying a box picks nothing: it is how a name is taken back.
    if (cut && e.target.closest(".edition") && e.target.value.trim() !== "") {
      cut.querySelector('input[name="title"]').checked = true;
    }
    sync();
  });
  form.addEventListener("change", sync);
  // The browser's back button can bring back what was typed.
  window.addEventListener("pageshow", sync);
  sync();
})();
