(function () {
  var all = Array.prototype.slice.call(document.querySelectorAll("section"));
  var asked = all.filter(function (s) { return s.dataset.n; });
  var key = "places-marks-" + document.body.dataset.key;
  var get = document.getElementById.bind(document);
  // By card its letter. Only the marks are kept, so that a closed page can be
  // gone on with.
  var marks = {}, at = 0;
  try { marks = JSON.parse(localStorage.getItem(key)) || {}; } catch (e) { /* none kept */ }
  function save() { try { localStorage.setItem(key, JSON.stringify(marks)); } catch (e) { /* the line still holds them */ } }
  function answered(s) { return !!marks[s.dataset.n]; }
  // For each sign: its accounts, then how many are right, wrong, can't tell.
  function line() {
    var out = ["places-1"];
    document.body.dataset.found.split(" ").forEach(function (f) {
      var sign = f.split("=")[0], n = { r: 0, w: 0, u: 0 };
      asked.forEach(function (s) { if (s.dataset.sign === sign && answered(s)) { n[marks[s.dataset.n]]++; } });
      if (n.r + n.w + n.u) { out.push(f + ":" + n.r + "+" + n.w + "+" + n.u); }
    });
    return out.join(" ");
  }
  function show(s) {
    s.querySelectorAll("[data-answer]").forEach(function (b) {
      var on = marks[s.dataset.n] === b.dataset.answer;
      b.classList.toggle("on", on);
      b.setAttribute("aria-pressed", on);
    });
  }
  function go(to) {
    at = Math.max(0, Math.min(all.length - 1, to));
    all.forEach(function (s, i) { s.hidden = i !== at; });
    var done = asked.filter(answered).length, s = all[at];
    get("where").textContent = (s.dataset.n ? "Account " + s.dataset.n + ". " : "") + done + " of " + asked.length + " done";
    get("bar").firstElementChild.style.width = (asked.length ? 100 * done / asked.length : 0) + "%";
    get("back").disabled = at === 0;
    get("next").disabled = at === all.length - 1;
    if (s.dataset.kind === "end") {
      get("line").value = line();
      get("done").textContent = done === asked.length ? "Done" : asked.length - done + " are still open";
      get("copied").textContent = "";
    }
    show(s);
    window.scrollTo(0, 0);
  }
  asked.forEach(function (s) {
    s.querySelectorAll("[data-answer]").forEach(function (b) {
      b.addEventListener("click", function () {
        marks[s.dataset.n] = b.dataset.answer;
        save(); show(s);
        // The answer stays in sight for a moment.
        setTimeout(function () { if (all[at] === s) { go(at + 1); } }, 250);
      });
    });
  });
  // Start goes to the first card without an answer.
  document.querySelector(".go").addEventListener("click", function () {
    var i = all.findIndex(function (s) { return s.dataset.n && !answered(s); });
    go(i < 0 ? all.length - 1 : i);
  });
  get("back").addEventListener("click", function () { go(at - 1); });
  get("next").addEventListener("click", function () { go(at + 1); });
  get("copy").addEventListener("click", function () {
    var said = function (t) { return function () { get("copied").textContent = t; }; };
    var byHand = function () {
      get("line").focus(); get("line").select();
      said(document.execCommand("copy") ? "Copied." : "The line is selected: copy it yourself.")();
    };
    if (navigator.clipboard && navigator.clipboard.writeText) { navigator.clipboard.writeText(get("line").value).then(said("Copied."), byHand); } else { byHand(); }
  });
  go(0);
})();
