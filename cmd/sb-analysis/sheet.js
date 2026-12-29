(function () {
  var pairs = Array.prototype.slice.call(document.querySelectorAll("section"));
  var line = document.getElementById("line"), state = document.getElementById("state");
  var key = "speech-marks-" + state.dataset.key, code = state.dataset.code, marks = {};
  // Only the marks are kept, so that a closed page can be gone on with.
  try { marks = JSON.parse(localStorage.getItem(key)) || {}; } catch (e) { marks = {}; }
  function show(note) {
    var out = [];
    pairs.forEach(function (s) {
      var m = marks[s.dataset.place];
      if (m) { out.push(s.dataset.place + m); s.dataset.done = ""; }
    });
    line.value = (code && out.length ? code + " " : "") + out.join(" ");
    state.textContent = "اخترت في " + out.length + " من " + pairs.length + (note ? ". " + note : "");
  }
  pairs.forEach(function (s) {
    s.querySelectorAll("input").forEach(function (i) {
      i.checked = marks[s.dataset.place] === i.value;
      i.addEventListener("change", function () {
        marks[s.dataset.place] = i.value;
        try { localStorage.setItem(key, JSON.stringify(marks)); } catch (e) { /* the line still holds them */ }
        show();
      });
    });
  });
  document.getElementById("copy").addEventListener("click", function () {
    var done = function () { show("نُسخ السطر"); };
    var byHand = function () {
      line.focus(); line.select();
      if (document.execCommand("copy")) { done(); } else { show("السطر محدَّد: انسخه بنفسك"); }
    };
    if (navigator.clipboard && navigator.clipboard.writeText) { navigator.clipboard.writeText(line.value).then(done, byHand); } else { byHand(); }
  });
  show();
})();
