(function () {
  var all = Array.prototype.slice.call(document.querySelectorAll("section"));
  var asked = all.filter(function (s) { return s.dataset.n; });
  var head = document.body.dataset.key, key = "marks-" + head;
  var get = document.getElementById.bind(document);
  // By card the mood's letter, then those that apply. Only the marks are kept,
  // so that a closed page can be gone on with.
  var marks = {}, at = 0;
  try { marks = JSON.parse(localStorage.getItem(key)) || {}; } catch (e) { /* none kept */ }
  function save() { try { localStorage.setItem(key, JSON.stringify(marks)); } catch (e) { /* the line still holds them */ } }
  function mood(s) { return (marks[s.dataset.n] || " ").charAt(0).trim(); }
  function flags(s) { return (marks[s.dataset.n] || " ").slice(1); }
  function of(part) { return asked.filter(function (s) { return !part || s.dataset.part === String(part); }); }
  function line(cards) {
    return [head].concat(cards.filter(mood).map(function (s) { return s.dataset.n + marks[s.dataset.n]; })).join(" ");
  }
  function press(b, on) { b.classList.toggle("on", on); b.setAttribute("aria-pressed", on); }
  function show(s) {
    s.querySelectorAll("[data-mood]").forEach(function (b) { press(b, mood(s) === b.dataset.mood); });
    s.querySelectorAll("[data-flag]").forEach(function (b) { press(b, flags(s).indexOf(b.dataset.flag) >= 0); });
  }
  function go(to) {
    at = Math.max(0, Math.min(all.length - 1, to));
    all.forEach(function (s, i) { s.hidden = i !== at; });
    var s = all[at], cards = of(s.dataset.part), done = cards.filter(mood).length, open = cards.length - done;
    get("where").textContent = (s.dataset.part ? "Part " + s.dataset.part + ": " : "") + done + " of " + cards.length + " done";
    get("bar").firstElementChild.style.width = (cards.length ? 100 * done / cards.length : 0) + "%";
    get("back").disabled = at === 0;
    get("next").disabled = at === all.length - 1;
    if (s.dataset.kind === "start") {
      s.querySelectorAll("[data-done]").forEach(function (x) { var c = of(x.dataset.done); x.textContent = c.filter(mood).length + " of " + c.length; });
      s.querySelector(".go").textContent = done ? "Go on" : "Start";
    }
    if (s.dataset.kind === "end") {
      s.querySelector(".done").textContent = "Part " + s.dataset.part + (open ? ": " + open + " still open" : " is done");
    }
    if (s.dataset.kind === "last") {
      get("last").textContent = open ? "Almost done" : "All done";
      get("open").textContent = open ? "Still open: " + open + ". Go to the start and tap Go on to get there." : "";
    }
    if (s.querySelector(".line")) { s.querySelector(".line").value = line(cards); s.querySelector(".copied").textContent = ""; }
    if (s.dataset.n) {
      show(s);
      var words = s.querySelector(".words"), more = s.querySelector(".more");
      if (more && !words.classList.contains("all")) { more.hidden = words.scrollHeight <= words.clientHeight + 2; }
    }
    window.scrollTo(0, 0);
  }
  function firstOpen() { return all.findIndex(function (s) { return s.dataset.n && !mood(s); }); }
  function setMood(s, m) {
    marks[s.dataset.n] = m + flags(s);
    save(); show(s);
    // The answer stays in sight for a moment.
    setTimeout(function () { if (all[at] === s) { go(at + 1); } }, 220);
  }
  function setFlag(s, f) {
    var on = flags(s), now = on.indexOf(f) >= 0 ? on.replace(f, "") : on + f;
    marks[s.dataset.n] = (mood(s) || " ") + now;
    save(); show(s);
  }
  asked.forEach(function (s) {
    s.querySelectorAll("[data-mood]").forEach(function (b) { b.addEventListener("click", function () { setMood(s, b.dataset.mood); }); });
    s.querySelectorAll("[data-flag]").forEach(function (b) { b.addEventListener("click", function () { setFlag(s, b.dataset.flag); }); });
    var more = s.querySelector(".more");
    if (more) { more.addEventListener("click", function () { s.querySelector(".words").classList.add("all"); more.hidden = true; }); }
  });
  document.querySelector(".go").addEventListener("click", function () { var i = firstOpen(); go(i < 0 ? all.length - 1 : i); });
  document.querySelectorAll("[data-go]").forEach(function (b) {
    b.addEventListener("click", function () {
      var cards = of(b.dataset.go), open = cards.filter(function (s) { return !mood(s); })[0];
      go(all.indexOf(open || cards[0]));
    });
  });
  get("back").addEventListener("click", function () { go(at - 1); });
  get("next").addEventListener("click", function () { go(at + 1); });
  document.querySelectorAll(".on-to").forEach(function (b) { b.addEventListener("click", function () { go(at + 1); }); });
  document.querySelectorAll(".copy").forEach(function (b) {
    var s = b.closest("section"), box = s.querySelector(".line");
    b.addEventListener("click", function () {
      var said = function (t) { return function () { s.querySelector(".copied").textContent = t; }; };
      var byHand = function () {
        box.focus(); box.select();
        said(document.execCommand("copy") ? "Copied." : "The line is selected: copy it yourself.")();
      };
      if (navigator.clipboard && navigator.clipboard.writeText) { navigator.clipboard.writeText(box.value).then(said("Copied."), byHand); } else { byHand(); }
    });
  });
  document.addEventListener("keydown", function (e) {
    if (e.ctrlKey || e.metaKey || e.altKey || e.repeat) { return; }
    var s = all[at], m = { 1: "p", 2: "n", 3: "o", 4: "u" }[e.key], f = { KeyA: "a", KeyS: "s", KeyI: "i" }[e.code];
    if (e.key === "ArrowLeft") { go(at - 1); } else if (e.key === "ArrowRight") { go(at + 1); } else if (s.dataset.n && m) { setMood(s, m); } else if (s.dataset.n && f) { setFlag(s, f); }
  });
  go(0);
})();
