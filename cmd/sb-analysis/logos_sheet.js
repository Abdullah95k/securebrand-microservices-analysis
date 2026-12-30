(function () {
  var all = Array.prototype.slice.call(document.querySelectorAll("section"));
  var code = document.body.dataset.code, key = "logo-marks-" + code;
  var get = document.getElementById.bind(document);
  // p: by picture {on: boxes that are logos, missing: count or null}; g: by
  // group its letter. Only the marks are kept, so that a closed page can be
  // gone on with.
  var marks = { p: {}, g: {} }, at = 0;
  try { marks = JSON.parse(localStorage.getItem(key)) || marks; } catch (e) { /* none kept */ }
  function save() { try { localStorage.setItem(key, JSON.stringify(marks)); } catch (e) { /* the line still holds them */ } }
  function picture(n) { return marks.p[n] || (marks.p[n] = { on: [], missing: null }); }
  function answered(s) {
    var n = s.dataset.n;
    return s.dataset.kind === "p" ? !!marks.p[n] && marks.p[n].missing !== null : s.dataset.kind === "g" ? !!marks.g[n] : true;
  }
  function line() {
    var out = [code];
    all.forEach(function (s) {
      if (!s.dataset.n || !answered(s)) { return; }
      if (s.dataset.kind === "g") { out.push("g" + s.dataset.n + marks.g[s.dataset.n]); return; }
      var m = marks.p[s.dataset.n];
      out.push([s.dataset.n].concat(m.on.slice().sort(function (a, b) { return a - b; })).join(".") + "+" + m.missing);
    });
    return out.join(" ");
  }
  function show(s) {
    var n = s.dataset.n;
    if (s.dataset.kind === "p") {
      var m = marks.p[n] || { on: [], missing: null };
      s.querySelectorAll("[data-box]").forEach(function (b) {
        var on = m.on.indexOf(+b.dataset.box) >= 0;
        b.classList.toggle("on", on);
        if (b.tagName === "BUTTON") { b.setAttribute("aria-pressed", on); }
      });
      s.querySelectorAll("[data-count]").forEach(function (b) { b.classList.toggle("on", m.missing === +b.dataset.count); });
    }
    if (s.dataset.kind === "g") {
      s.querySelectorAll("[data-answer]").forEach(function (b) { b.classList.toggle("on", marks.g[n] === b.dataset.answer); });
    }
  }
  function go(to) {
    at = Math.max(0, Math.min(all.length - 1, to));
    all.forEach(function (s, i) { s.hidden = i !== at; });
    var asked = all.filter(function (s) { return s.dataset.n; }), done = asked.filter(answered).length, s = all[at];
    get("where").textContent = s.dataset.n ? (s.dataset.kind === "p" ? "Picture " : "Group ") + s.dataset.n + ". " + done + " of " + asked.length + " done" : done + " of " + asked.length + " done";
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
  // The answer that finishes a card stays in sight for a moment.
  function finish(s) { save(); show(s); setTimeout(function () { if (all[at] === s) { go(at + 1); } }, 250); }
  all.forEach(function (s) {
    var n = s.dataset.n;
    s.querySelectorAll("button[data-box]").forEach(function (b) {
      b.addEventListener("click", function () {
        var on = picture(n).on, i = on.indexOf(+b.dataset.box);
        if (i < 0) { on.push(+b.dataset.box); } else { on.splice(i, 1); }
        save(); show(s);
      });
    });
    s.querySelectorAll("[data-count]").forEach(function (b) {
      b.addEventListener("click", function () { picture(n).missing = +b.dataset.count; finish(s); });
    });
    s.querySelectorAll("[data-answer]").forEach(function (b) {
      b.addEventListener("click", function () { marks.g[n] = b.dataset.answer; finish(s); });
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
