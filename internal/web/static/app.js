// The forms of the web client: fields are checked here as they are left,
// and by the server when the form is sent, and what is wrong is said at
// the field, with all that was typed still there. Repositories are chosen
// from those nerdr has. Without this script the forms work as plain ones:
// the server checks all of it either way.
(function () {
  "use strict";

  function make(tag, attrs, parent) {
    var el = document.createElement(tag);
    Object.keys(attrs || {}).forEach(function (k) {
      if (k === "text") el.textContent = attrs[k]; else el.setAttribute(k, attrs[k]);
    });
    if (parent) parent.appendChild(el);
    return el;
  }
  function changed(field) { field.dispatchEvent(new Event("input", { bubbles: true })); }
  var count = 0;
  function newID(what) { return what + "-" + (++count); }

  // ---- choosing repositories ----

  // What nerdr says it has; none is an answer too, and then none can be chosen.
  var knownList = document.getElementById("known-repos");
  var said = !!knownList && knownList.hasAttribute("data-said");
  var known = said ? Array.from(knownList.querySelectorAll("option"), function (o) { return o.value; }) : [];
  function split(text) { return text.split(/[\s,]+/).filter(function (v, i, all) { return v && all.indexOf(v) === i; }); }

  // picker puts a list to choose from in the place of field, which keeps
  // the names, comma separated, and is what is sent.
  function picker(field, label) {
    var values = split(field.value), active = -1, shown = [];
    var box = make("div", { class: "picker" });
    field.before(box);
    var text = make("input", { type: "text", role: "combobox", autocomplete: "off", "aria-expanded": "false", "aria-autocomplete": "list" }, box);
    var list = make("ul", { role: "listbox", id: newID("repos"), "aria-multiselectable": "true", "aria-label": "Repos in nerdr", hidden: "" }, box);
    text.setAttribute("aria-controls", list.id);
    if (label) text.setAttribute("aria-label", label);
    if (field.id) { text.id = field.id; field.removeAttribute("id"); }
    box.appendChild(field);
    field.type = "hidden";
    field._box = box; field._focus = text; box._field = field;

    field._set = function (v) { values = split(v); store(); };
    function store() { field.value = values.join(", "); draw(); changed(field); }
    function toggle(name) {
      var i = values.indexOf(name);
      if (i < 0) values.push(name); else values.splice(i, 1);
      text.value = "";
      store();
    }
    function draw() {
      box.querySelectorAll(".chip").forEach(function (c) { c.remove(); });
      values.forEach(function (name) {
        var there = known.indexOf(name) >= 0;
        var chip = make("span", { class: "chip" + (there ? "" : " bad"), text: name });
        if (!there) chip.title = "nerdr has no repo of this name";
        var gone = make("button", { type: "button", "aria-label": "Remove " + name, text: "×" }, chip);
        gone.addEventListener("click", function () { toggle(name); text.focus(); });
        text.before(chip);
      });
      text.placeholder = values.length ? "" : "Choose repos";
    }
    function open() {
      var q = text.value.trim().toLowerCase();
      shown = known.filter(function (name) { return name.toLowerCase().indexOf(q) >= 0; });
      list.textContent = "";
      shown.forEach(function (name, i) {
        var o = make("li", { role: "option", id: list.id + "-" + i, "aria-selected": values.indexOf(name) >= 0, text: name }, list);
        o.addEventListener("mousedown", function (e) { e.preventDefault(); });
        o.addEventListener("click", function () { toggle(name); text.focus(); open(); });
      });
      if (!shown.length) make("li", { class: "none", role: "presentation", text: known.length ? "No repo in nerdr matches “" + text.value.trim() + "”" : "nerdr has no repos" }, list);
      list.hidden = false;
      text.setAttribute("aria-expanded", "true");
      mark(q && shown.length ? 0 : -1);
    }
    function close() {
      list.hidden = true;
      text.setAttribute("aria-expanded", "false");
      mark(-1);
    }
    function mark(i) {
      active = i;
      Array.from(list.children).forEach(function (o, n) { o.classList.toggle("active", n === i); });
      if (i < 0) { text.removeAttribute("aria-activedescendant"); return; }
      text.setAttribute("aria-activedescendant", list.id + "-" + i);
      list.children[i].scrollIntoView({ block: "nearest" });
    }
    text.addEventListener("focus", open);
    text.addEventListener("click", open);
    text.addEventListener("input", open);
    text.addEventListener("blur", function () {
      if (known.indexOf(text.value.trim()) >= 0 && values.indexOf(text.value.trim()) < 0) toggle(text.value.trim());
      close();
    });
    text.addEventListener("keydown", function (e) {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        if (list.hidden) { open(); return; }
        if (shown.length) mark((active + (e.key === "ArrowDown" ? 1 : active < 0 ? 0 : -1) + shown.length) % shown.length);
      } else if (e.key === "Enter") {
        e.preventDefault(); // it chooses here, and never sends the form
        if (!list.hidden && active >= 0) { toggle(shown[active]); open(); }
      } else if (e.key === "Escape" && (!list.hidden || text.value)) {
        e.preventDefault();
        text.value = ""; // called off: leaving the field is not to choose it
        close();
      } else if (e.key === "Backspace" && !text.value && values.length) {
        toggle(values[values.length - 1]);
        open();
      }
    });
    box.addEventListener("click", function (e) { if (e.target === box) text.focus(); });
    field._check = function () { return text.value.trim() ? "“" + text.value.trim() + "” is not chosen. Pick a repo from the list." : ""; };
    draw();
  }

  // mapEditor puts a row for each rule in the place of the text of a map
  // of services to repositories. A line is written anew only when it is
  // changed: comments, blank lines and the way the others are written stay.
  function mapEditor(field) {
    var box = make("div", { class: "map", role: "group", "aria-label": "Service-to-repo map" });
    field.before(box);
    var rows = make("div", {}, box);
    var add = make("button", { type: "button", text: "Add rule" }, box);
    box.appendChild(field);
    field.hidden = true;
    field._box = box; field._focus = add; box._field = field;

    function store() {
      field.value = Array.from(rows.children, function (r) { return r._line(); }).filter(function (l) { return l !== null; }).join("\n");
      changed(field);
    }
    function rule(r) { return !r.hidden; } // a row that is seen, not a blank line kept
    function row(raw) { // raw is the line as it stands, null for a new one
      var r = make("div", { class: "map-row" }, rows), line = (raw || "").trim(), touched = raw === null;
      if (raw !== null && !line) {
        r.hidden = true;
        r._line = function () { return raw; };
        return r;
      }
      var note = line.charAt(0) === "#", at = line.indexOf("=");
      function touch(e) { e.stopPropagation(); touched = true; store(); }
      var name = make("input", { type: "text", "aria-label": note ? "Comment" : "Service", placeholder: "service, or web-*" }, r);
      name.value = note || at < 0 ? line : line.slice(0, at).trim();
      name.addEventListener("input", touch);
      r._name = name;
      if (note) {
        name.className = "note";
        r._line = function () {
          var text = name.value.trim();
          return !touched ? raw : !text ? null : text.charAt(0) === "#" ? text : "# " + text;
        };
      } else {
        make("span", { "aria-hidden": "true", text: "→" }, r);
        var repos = make("input", { type: "text" }, r);
        repos.value = at < 0 ? "" : line.slice(at + 1).trim();
        picker(repos, "Repos for this service");
        repos.addEventListener("input", touch);
        r._repos = repos;
        r._line = function () { return !touched ? raw : name.value.trim() || repos.value ? name.value.trim() + " = " + repos.value : null; };
      }
      var up = make("button", { type: "button", title: "Move up: the first matching rule wins", "aria-label": "Move rule up", text: "↑" }, r);
      up.addEventListener("click", function () { 
        var before = r.previousElementSibling;
        while (before && !rule(before)) before = before.previousElementSibling;
        if (before) { before.before(r); up.focus(); store(); }
      });
      var gone = make("button", { type: "button", "aria-label": "Remove rule", text: "×" }, r);
      gone.addEventListener("click", function () { r.remove(); add.focus(); store(); });
      return r;
    }
    if (field.value) field.value.split("\n").forEach(row);
    add.addEventListener("click", function () { row(null)._name.focus(); });
    field._check = function () {
      field._focus = add;
      var n = 0;
      for (var r of rows.children) {
        var left = r._repos && r._repos._check();
        if (!r._repos || (r._line() === null && !left)) continue;
        n++;
        var name = r._name.value.trim(), wrong = "";
        field._focus = r._name;
        if (!name) wrong = "needs a service name.";
        else if (/^#|=/.test(name)) wrong = "has a service name that starts with # or contains =.";
        else if (left) { wrong = "is not complete: " + left; field._focus = r._repos._focus; }
        else if (!r._repos.value) { wrong = "needs at least one repo."; field._focus = r._repos._focus; }
        if (wrong) return "Rule " + n + " " + wrong;
      }
      return "";
    };
  }

  // When nerdr does not say, not reached for one, the names are typed as before.
  if (said) {
    document.querySelectorAll("input[data-repos]").forEach(function (f) { picker(f); });
    document.querySelectorAll("textarea[data-repo-map]").forEach(mapEditor);
  }

  // The repos a finding is sent with are those of the issue it is sent as:
  // they are proposed anew when another is chosen.
  document.querySelectorAll("input[name=repos_of]").forEach(function (of) {
    var form = of.form;
    function follow() {
      var lead = form.querySelector("input[type=radio][name=lead]:checked");
      if (!lead) return;
      // One already under way can have others combined into it, but not be sent.
      var can = lead.dataset.leadRepos !== undefined, note = form.querySelector("[data-under-way]");
      form.querySelector("details.send").hidden = !can;
      if (note) note.hidden = can;
      if (!can || lead.value === of.value) return;
      var field = form.querySelector("input[name=repos]"), names = lead.dataset.leadRepos;
      if (field._set) field._set(names); else field.value = names;
      of.value = lead.value;
    }
    form.addEventListener("change", function (e) { if (e.target.name === "lead") follow(); });
    window.addEventListener("pageshow", follow); // a browser can bring back the choice made before
  });

  // ---- the task, for the repositories chosen ----

  // A task that names its repositories is written anew when others are
  // chosen, as long as nobody has changed it; one somebody has changed is
  // theirs, and it is said which repositories it was written for.
  document.querySelectorAll("textarea[data-task-for]").forEach(function (task) {
    var repos = byName(task.form, "repos"), notice = null;
    function names() { return split(repos.value).join(", "); }
    function written(to) { return task.dataset.taskFor.replace(/\r\n?/g, "\n").split(task.dataset.repoMark).join(to); }
    // The text as it was written last. Of the first the browser is asked:
    // it drops a line break a text area starts with.
    var at = names(), last = task.defaultValue;
    function follow() {
      var to = names();
      if (to && to !== at && task.value === last) {
        task.value = written(to);
        last = task.value;
        at = to;
      }
      var text = to && to !== at ? "You have edited these instructions, so they were not updated. They were written for " + (at || "no repo") + "; check that they fit " + to + "." : "";
      if (notice && notice.textContent === text) return;
      if (notice) notice.remove();
      notice = text ? make("p", { class: "field-note", role: "status", text: text }) : null;
      if (notice) task.after(notice);
    }
    repos.addEventListener("input", follow);
    task.addEventListener("input", follow);
  });

  // ---- checking fields ----

  var checks = {
    url: function (v) {
      try { var u = new URL(v); if ((u.protocol === "http:" || u.protocol === "https:") && u.host) return ""; } catch (e) { /* said below */ }
      return "Enter a full address that starts with http:// or https://.";
    },
    path: function (v) { return v.charAt(0) === "/" ? "" : "Enter the full path, starting with /."; },
    folder: function (v) { return /^(\/|~\/|~$)/.test(v) ? "" : "Enter the full path, starting with / or ~/."; }
  };

  // byName finds a form's field by its name alone: form.elements goes by
  // id too, and the field a picker is typed in has the id of the one sent.
  function byName(form, name) {
    return Array.from(form.elements).find(function (f) { return f.name === name; });
  }

  function asked(field) { // whether the field must be filled in now
    if (field.required || field.dataset.required !== undefined && !field.dataset.when) return true;
    var when = (field.dataset.when || "").split("=");
    return when.length === 2 && byName(field.form, when[0]).value === when[1];
  }

  // problem says what is wrong with a field, or "".
  function problem(field) {
    if (field._check) { var p = field._check(); if (p) return p; }
    var v = field.value.trim(), number = field.type === "number";
    if (number && field.validity.badInput) return "Enter a whole number.";
    if (!v) return asked(field) ? field.dataset.required || "Fill in this field." : "";
    if (number) {
      var min = field.min === "" ? -Infinity : +field.min, max = field.max === "" ? Infinity : +field.max;
      if (!/^-?\d+$/.test(v)) return "Enter a whole number.";
      if (+v < min || +v > max) return max === Infinity ? "Enter " + min + " or more." : "Enter a number from " + min + " to " + max + ".";
    }
    if (field.dataset.after) {
      var from = byName(field.form, field.dataset.after);
      if (from.value && v <= from.value) return "Must be later than the start.";
    }
    return checks[field.dataset.check] ? checks[field.dataset.check](v) : "";
  }

  // say puts text at the field, in place of what was said there; "" takes it away.
  function say(field, text) {
    var target = field._focus || field;
    if (field._error) {
      field._error.remove();
      field._marked.removeAttribute("aria-invalid");
      field._marked.removeAttribute("aria-describedby");
      (field._box || field).classList.remove("invalid");
      field._error = null;
    }
    if (!text) return;
    field._error = make("p", { class: "field-error", id: newID("error"), text: text });
    field._marked = target;
    (field._box || field).after(field._error);
    (field._box || field).classList.add("invalid");
    target.setAttribute("aria-invalid", "true");
    target.setAttribute("aria-describedby", field._error.id);
  }

  function there(field) { // a field that is sent, and is seen
    return field.name && !field.disabled && (field._box || field.type !== "hidden") && !/^(submit|button|checkbox)$/.test(field.type) &&
      !(field._box || field).closest("[hidden]");
  }
  function fieldOf(el) {
    var box = el.closest(".map") || el.closest(".picker");
    return box ? box._field : el;
  }

  // sayForm says what is wrong with all of a form, by the button it was sent
  // with, or its last ones: not in a part of it that is folded away.
  function sayForm(form, text, button) {
    if (form._error) form._error.remove();
    form._error = null;
    if (!text) return;
    form._error = make("div", { class: "flash err", role: "alert", text: text });
    var foot = button && button.closest(".actions, .bulk") ||
      Array.from(form.querySelectorAll(".actions, .bulk")).filter(function (a) { return !a.closest("details:not([open]), [hidden]"); }).pop();
    if (foot) foot.before(form._error); else form.appendChild(form._error);
    form._error.scrollIntoView({ block: "nearest" });
  }

  function send(form, button) {
    var data = new FormData(form);
    if (button && button.name) data.append(button.name, button.value);
    var buttons = Array.from(form.elements).filter(function (b) { return b.type === "submit" && !b.disabled; });
    function busy(on) { form._busy = on; form.setAttribute("aria-busy", on); buttons.forEach(function (b) { b.disabled = on; }); }
    busy(true);
    fetch(form.getAttribute("action"), {
      method: "POST", headers: { "X-Logmaster-Form": "1" },
      body: form.enctype === "multipart/form-data" ? data : new URLSearchParams(data)
    }).then(function (res) {
      if ((res.headers.get("Content-Type") || "").indexOf("application/json") === 0) return res.json();
      return res.text().then(function (t) { return { error: t.trim() || "The server answered " + res.status + "." }; });
    }).then(function (answer) {
      if (answer.to) { location.assign(answer.to); return; }
      busy(false);
      var field = answer.field && byName(form, answer.field);
      if (!field || !there(field)) { sayForm(form, answer.error, button); return; }
      say(field, answer.error);
      (field._focus || field).focus();
    }).catch(function () {
      busy(false);
      sayForm(form, "No answer from logmaster. Check that it is running, and reload the page to see whether the change was made.", button);
    });
  }

  function wire(form) {
    form.noValidate = true; // said here, at the field, and not by the browser
    form.addEventListener("submit", function (e) {
      if (form._busy) { e.preventDefault(); return; }
      sayForm(form, "");
      var first = null;
      Array.from(form.elements).forEach(function (field) {
        if (!field.name) return;
        // A button may set a field itself, whatever stands in it.
        var skip = e.submitter && e.submitter.dataset.skip === field.name;
        var wrong = there(field) && !skip ? problem(field) : "";
        say(field, wrong);
        if (wrong && !first) first = field;
      });
      if (first) {
        e.preventDefault();
        (first._focus || first).focus();
        return;
      }
      // A search, and a button that shows another page, go as they are.
      if (form.method !== "post" || (e.submitter && e.submitter.hasAttribute("formaction"))) return;
      e.preventDefault();
      send(form, e.submitter);
    });
    form.addEventListener("focusout", function (e) {
      var field = fieldOf(e.target);
      if (!field.name || !field._touched || (field._box && field._box.contains(e.relatedTarget))) return;
      say(field, there(field) ? problem(field) : "");
    });
    form.addEventListener("input", function (e) {
      var field = fieldOf(e.target);
      field._touched = true;
      if (field._error) say(field, problem(field));
    });
    form.addEventListener("change", function () { // what is asked for may hang on another field
      Array.from(form.elements).forEach(function (field) { if (field._error && !there(field)) say(field, ""); });
    });
  }
  // What the server made of the parts kept up to date, before it is changed here.
  document.querySelectorAll("[data-live]").forEach(function (part) { part._was = part.innerHTML; });
  document.querySelectorAll("form[data-form]").forEach(wire);

  // What the server said of a field on a page it made.
  document.querySelectorAll("[data-error-field]").forEach(function (el) {
    var field = document.querySelector("form[data-form] [name='" + el.dataset.errorField + "']");
    if (field && there(field)) say(field, el.dataset.error);
  });

  // ---- the bar of an error ----

  // A quick choice opens its panel above the details, and closes it again;
  // one is open at a time, and what is typed in the others stays.
  var acts = document.querySelector(".acts"), typed = false;
  // While a form is sent its panel stays: what is wrong may be said there.
  function sending() { return Array.from(document.forms).some(function (f) { return f._busy; }); }
  if (acts) {
    var choices = Array.from(document.querySelectorAll(".quick a[href^='#']"));
    var panelOf = function (a) { return document.getElementById(a.hash.slice(1)); };
    var show = function (which) { // none for null
      choices.forEach(function (a) {
        panelOf(a).classList.toggle("open", a === which);
        a.setAttribute("aria-expanded", a === which);
      });
    };
    acts.classList.add("js");
    choices.forEach(function (a) {
      a.setAttribute("role", "button");
      a.setAttribute("aria-controls", a.hash.slice(1));
      a.addEventListener("click", function (e) {
        e.preventDefault();
        if (sending()) return;
        var panel = panelOf(a);
        if (panel.classList.contains("open")) { show(null); return; }
        show(a);
        var top = panel.getBoundingClientRect().top;
        if (top < 60 || top > window.innerHeight / 2) panel.scrollIntoView({ block: "start" });
      });
      a.addEventListener("keydown", function (e) {
        if (e.key === " ") { e.preventDefault(); a.click(); }
      });
    });
    show(choices.find(function (a) { return a.hash === location.hash; }) ||
      choices.find(function (a) { return panelOf(a).classList.contains("open"); }) || null);
    acts.addEventListener("input", function () { typed = true; });
  }

  // The arrow keys go to the errors beside this one: not from a field or a
  // log, which use them, nor away from something typed and not sent.
  document.addEventListener("keydown", function (e) {
    var rel = { ArrowLeft: "prev", ArrowRight: "next" }[e.key];
    if (!rel || typed || sending() || e.defaultPrevented || e.ctrlKey || e.altKey || e.metaKey || e.shiftKey ||
      e.target.closest("input, select, textarea, pre")) return;
    var to = document.querySelector(".steps a[rel=" + rel + "]");
    if (to) { e.preventDefault(); location.assign(to.href); }
  });

  // ---- the list of issues, kept up to date ----

  // The page is asked for again every few seconds, and the parts of it that
  // have changed are put in place. The filter is no such part: what is typed
  // there stays.
  var every = 3000;
  // What is pressed, until its click has come: that is lost if the element
  // is replaced in between.
  var pressed = null, letGo = null;
  function release() {
    if (!letGo) letGo = setTimeout(function () { pressed = letGo = null; }, 300);
  }
  document.addEventListener("pointerdown", function (e) { clearTimeout(letGo); letGo = null; pressed = e.target; }, true);
  document.addEventListener("pointerup", release, true);
  document.addEventListener("pointercancel", release, true);
  // The release itself may not be told, as over the list of a select.
  document.addEventListener("pointermove", function (e) { if (pressed && !e.buttons) release(); }, true);
  // held says whether a part is in use, and must not change under the user:
  // above all, issues ticked are acted on as they were when ticked.
  function held(part) {
    var selected = window.getSelection();
    return part.querySelector("input[name=id]:checked, :focus-visible, [aria-busy=true]") ||
      pressed && part.contains(pressed) ||
      part.contains(document.activeElement) && document.activeElement.closest(".bulk") ||
      selected && !selected.isCollapsed && selected.containsNode(part, true) ||
      Array.from(part.querySelectorAll(".bulk select, .bulk input")).some(function (f) { return !f.hidden && f.value; });
  }
  function update(fresh) {
    document.querySelectorAll("[data-live]").forEach(function (part) {
      var now = fresh.querySelector("[data-live='" + part.dataset.live + "']");
      if (!now || now.innerHTML === part._was || held(part)) return;
      part.innerHTML = part._was = now.innerHTML;
      part.querySelectorAll("form[data-form]").forEach(wire);
    });
  }
  if (document.querySelector("[data-live=list]")) {
    var timer = null, asking = false;
    var refresh = function () {
      clearTimeout(timer);
      if (document.hidden || asking) return; // asked again when the page is seen
      asking = true;
      fetch(location.href, { cache: "no-store", signal: AbortSignal.timeout(30000) }).then(function (res) {
        return res.ok ? res.text() : null;
      }).then(function (text) {
        if (text !== null) update(new DOMParser().parseFromString(text, "text/html"));
      }).catch(function () { /* not reached: tried again */ }).then(function () {
        asking = false;
        timer = setTimeout(refresh, every);
      });
    };
    document.addEventListener("visibilitychange", refresh);
    timer = setTimeout(refresh, every);
  }

  // A page gone back to is not still sending. Only one that was is loaded
  // anew: in any other, what is typed and not sent stays.
  window.addEventListener("pageshow", function (e) {
    if (e.persisted && sending()) location.reload();
  });
})();
