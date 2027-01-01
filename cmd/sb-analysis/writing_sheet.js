(function () {
  var all = Array.prototype.slice.call(document.querySelectorAll("section"));
  var code = document.body.dataset.code, key = "writing-marks-" + code;
  var get = document.getElementById.bind(document);
  // By picture: a letter for each text, "-" while it has none. Only the marks
  // are kept, so that a closed page can be gone on with.
  var marks = {}, at = 0;
  try { marks = JSON.parse(localStorage.getItem(key)) || marks; } catch (e) { /* none kept */ }
  function save() { try { localStorage.setItem(key, JSON.stringify(marks)); } catch (e) { /* the line still holds them */ } }
  function texts(s) { return s.querySelectorAll("[data-text]"); }
  function of(s) {
    var m = marks[s.dataset.n] || "", n = texts(s).length;
    while (m.length < n) { m += "-"; }
    return m;
  }
  function answered(s) { return !s.dataset.n || of(s).indexOf("-") < 0; }
  function line() {
    var out = [code];
    all.forEach(function (s) { if (s.dataset.n && answered(s)) { out.push(s.dataset.n + of(s)); } });
    return out.join(" ");
  }
  function show(s) {
    if (!s.dataset.n) { return; }
    var m = of(s);
    texts(s).forEach(function (t, i) {
      t.querySelectorAll("[data-grade]").forEach(function (b) {
        var on = m[i] === b.dataset.grade;
        b.classList.toggle("on", on);
        b.setAttribute("aria-pressed", on);
      });
    });
  }
  function go(to) {
    at = Math.max(0, Math.min(all.length - 1, to));
    all.forEach(function (s, i) { s.hidden = i !== at; });
    var asked = all.filter(function (s) { return s.dataset.n; }), done = asked.filter(answered).length, s = all[at];
    get("where").textContent = (s.dataset.n ? "Picture " + (asked.indexOf(s) + 1) + ". " : "") + done + " of " + asked.length + " done";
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
  all.forEach(function (s) {
    texts(s).forEach(function (t, i) {
      t.querySelectorAll("[data-grade]").forEach(function (b) {
        b.addEventListener("click", function () {
          var was = answered(s), m = of(s);
          marks[s.dataset.n] = m.slice(0, i) + b.dataset.grade + m.slice(i + 1);
          save(); show(s);
          // The answer that finishes a card stays in sight for a moment.
          if (!was && answered(s)) { setTimeout(function () { if (all[at] === s) { go(at + 1); } }, 350); }
        });
      });
    });
  });
  document.querySelectorAll(".zoom").forEach(function (b) {
    b.addEventListener("click", function () { b.setAttribute("aria-pressed", b.classList.toggle("on")); });
  });
  // Start goes to the first card without an answer.
  document.querySelector(".go").addEventListener("click", function () {
    var i = all.findIndex(function (s) { return !answered(s); });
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
