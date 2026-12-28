// The page's behaviour beyond plain HTML. Every part is optional: without
// this script the pages still work, they only do not update by themselves.
// Inline handlers are not allowed by the page's Content-Security-Policy.

// Asks before submitting forms marked with data-confirm.
document.addEventListener("submit", function (event) {
  var text = event.target.getAttribute("data-confirm");
  if (text && !window.confirm(text)) {
    event.preventDefault();
  }
});

// "/" focuses the search field in the header, unless one is typing.
document.addEventListener("keydown", function (event) {
  if (event.key !== "/" || event.ctrlKey || event.metaKey || event.altKey) {
    return;
  }
  var t = event.target;
  if (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName)) {
    return;
  }
  var field = document.getElementById("site-q");
  if (field) {
    event.preventDefault();
    field.focus();
    field.select();
  }
});

// Storage may be missing or refused (private windows); nothing depends on it.
function store(key, value) {
  try {
    if (value === undefined) {
      return window.sessionStorage.getItem(key);
    }
    if (value === null) {
      window.sessionStorage.removeItem(key);
    } else {
      window.sessionStorage.setItem(key, value);
    }
  } catch (e) {
    return null;
  }
  return null;
}

// Drafts survive a failed send. Sending a form with a text keeps a copy;
// the next page either is a refusal that keeps the text (data-keep-draft:
// an expired sign-in, nobody to ask) or the copy is dropped. After the
// sign-in, the copy goes back into the same form on the same page.
var draftKey = "barcamp-draft";
document.addEventListener("submit", function (event) {
  var form = event.target;
  var body = form.querySelector("textarea[name=body]");
  if (event.defaultPrevented || !body || !body.value) {
    return;
  }
  var thread = form.querySelector("input[name=thread]");
  store(draftKey, JSON.stringify({
    page: location.pathname + location.search, action: form.getAttribute("action"),
    thread: thread ? thread.value : "", body: body.value, kept: false, at: Date.now()
  }));
});
(function () {
  var draft;
  try {
    draft = JSON.parse(store(draftKey) || "null");
  } catch (e) {
    draft = null;
  }
  if (!draft || Date.now() - draft.at > 3600000) {
    store(draftKey, null);
    return;
  }
  if (document.querySelector("[data-keep-draft]")) {
    draft.kept = true;
    store(draftKey, JSON.stringify(draft));
    return;
  }
  if (!draft.kept) {
    store(draftKey, null); // it was sent
    return;
  }
  var forms = document.querySelectorAll("form[action]");
  for (var i = 0; i < forms.length; i++) {
    var form = forms[i];
    var thread = form.querySelector("input[name=thread]");
    var body = form.querySelector("textarea[name=body]");
    if (form.getAttribute("action") === draft.action && body && !body.value &&
        (thread ? thread.value : "") === draft.thread) {
      body.value = draft.body;
      var note = document.createElement("p");
      note.className = "meta draft-note";
      note.setAttribute("role", "status");
      note.textContent = "Your unsent text is back. Check it and send it again.";
      form.insertBefore(note, body);
      body.focus();
      store(draftKey, null);
      return;
    }
  }
})();

// Times: the server writes UTC; the page shows the reader's local time on
// hover, and a tap or Enter on a relative time shows the absolute one, so
// touch and keyboard readers reach it too.
var localFormat = window.Intl ? new Intl.DateTimeFormat(undefined, {
  weekday: "short", day: "numeric", month: "short", year: "numeric", hour: "2-digit", minute: "2-digit"
}) : null;
var clockFormat = window.Intl ? new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" }) : null;
// data-local: an absolute time ("" or "datetime"), a "date", a "day"
// heading or a "stamp", written in UTC by the server.
var localFormats = window.Intl ? {
  "": localFormat, datetime: localFormat,
  date: new Intl.DateTimeFormat(undefined, { day: "numeric", month: "short", year: "numeric" }),
  day: new Intl.DateTimeFormat(undefined, { weekday: "long", day: "numeric", month: "long", year: "numeric" })
} : null;
var dayMonthFormat = window.Intl ? new Intl.DateTimeFormat(undefined, {
  day: "numeric", month: "short", hour: "2-digit", minute: "2-digit"
}) : null;
// A "stamp" is the time of day, with the day when it is not today and the
// year when it is not this one.
function stamp(at) {
  var now = new Date();
  if (at.toDateString() === now.toDateString()) {
    return clockFormat.format(at);
  }
  return at.getFullYear() === now.getFullYear() ? dayMonthFormat.format(at) : localFormat.format(at);
}
function localTimes(root) {
  root.querySelectorAll("time[datetime]").forEach(function (el) {
    var at = new Date(el.getAttribute("datetime"));
    if (isNaN(at) || !localFormat) {
      return;
    }
    el.title = localFormat.format(at);
    if (el.hasAttribute("data-clock")) {
      el.textContent = clockFormat.format(at);
    }
    if (el.getAttribute("data-local") === "stamp") {
      el.textContent = stamp(at);
    }
    var format = el.hasAttribute("data-local") && localFormats[el.getAttribute("data-local")];
    if (format) {
      el.textContent = format.format(at);
    }
    if (el.hasAttribute("data-ago") && !el.hasAttribute("data-absolute")) {
      el.textContent = ago(at.getTime()) || localFormats.date.format(at); // beyond a month, the reader's date
    }
    if (el.hasAttribute("data-ago") && !el.hasAttribute("tabindex")) {
      el.tabIndex = 0;
      el.setAttribute("role", "button");
      el.setAttribute("aria-label", el.textContent + ", " + el.title + ". Show the date");
    }
  });
}
// Lists grouped by day (data-days, the timeline and the transcript) have
// headings for UTC days from the server; the reader's days may start
// elsewhere. The headings are rebuilt from the first one, across the lists
// of one group in page order.
function localDays() {
  if (!localFormats) {
    return;
  }
  var model = {}, last = {};
  document.querySelectorAll("[data-days]").forEach(function (list) {
    var group = list.getAttribute("data-days");
    Array.prototype.forEach.call(list.children, function (el) {
      if (el.classList.contains("day")) {
        model[group] = model[group] || el.cloneNode(true);
        el.remove();
      }
    });
    Array.prototype.forEach.call(list.querySelectorAll(":scope > [data-day-item]"), function (item) {
      var time = item.querySelector("time[datetime]");
      var at = time && new Date(time.getAttribute("datetime"));
      if (!at || isNaN(at) || !model[group]) {
        return;
      }
      var key = at.getFullYear() + "-" + at.getMonth() + "-" + at.getDate();
      if (key !== last[group]) {
        var head = model[group].cloneNode(true);
        head.querySelector("time").setAttribute("datetime", time.getAttribute("datetime"));
        list.insertBefore(head, item);
      }
      last[group] = key;
    });
  });
}
localDays();
localTimes(document);
function toggleTime(el) {
  if (!el.hasAttribute("data-ago")) {
    return;
  }
  if (el.hasAttribute("data-absolute")) {
    el.removeAttribute("data-absolute");
    var at = new Date(el.getAttribute("datetime"));
    el.textContent = ago(at.getTime()) || localFormats.date.format(at);
  } else {
    el.setAttribute("data-absolute", "");
    el.textContent = el.title;
  }
}
document.addEventListener("click", function (event) {
  var el = event.target.closest && event.target.closest("time[data-ago]");
  if (el) {
    toggleTime(el);
  }
});
document.addEventListener("keydown", function (event) {
  if ((event.key === "Enter" || event.key === " ") && event.target.matches && event.target.matches("time[data-ago]")) {
    event.preventDefault();
    toggleTime(event.target);
  }
});

// Relative times say the same as the server's (web.go, ago) and stay
// current while the page is open.
function ago(then) {
  var minutes = Math.floor((Date.now() - then) / 60000);
  if (minutes < 1) {
    return "just now";
  }
  if (minutes < 60) {
    return minutes + " min ago";
  }
  var hours = Math.floor(minutes / 60);
  if (hours < 24) {
    return hours + " h ago";
  }
  if (hours < 48) {
    return "yesterday";
  }
  if (hours < 30 * 24) {
    return Math.floor(hours / 24) + " days ago";
  }
  return null; // a date, which does not change
}
setInterval(function () {
  // a page left open past midnight names the day
  document.querySelectorAll('time[data-local="stamp"]').forEach(function (el) {
    var at = new Date(el.getAttribute("datetime"));
    if (!isNaN(at) && clockFormat) {
      el.textContent = stamp(at);
    }
  });
  document.querySelectorAll("time[data-ago]:not([data-absolute])").forEach(function (el) {
    var text = ago(Date.parse(el.getAttribute("datetime")));
    if (text) {
      el.textContent = text;
    }
  });
}, 60000);

// Marks the words of the search that led to a transcript, and the
// secrets the server's scan found in a held part, in the parts' text.
function markText(root, words, className) {
  if (!root || !words.length) {
    return null;
  }
  var pattern = new RegExp("(" + words.map(function (w) {
    return w.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  }).join("|") + ")", "gi");
  var walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  var nodes = [];
  for (var n = walker.nextNode(); n; n = walker.nextNode()) {
    if (n.parentNode.closest("summary, .secret-marks, mark, script")) {
      continue;
    }
    pattern.lastIndex = 0;
    if (pattern.test(n.nodeValue)) {
      nodes.push(n);
    }
  }
  var first = null;
  nodes.forEach(function (node) {
    var parts = node.nodeValue.split(pattern);
    var frag = document.createDocumentFragment();
    parts.forEach(function (part, i) {
      if (i % 2 === 1) {
        var mark = document.createElement("mark");
        mark.className = className;
        mark.textContent = part;
        frag.appendChild(mark);
        first = first || mark;
      } else if (part) {
        frag.appendChild(document.createTextNode(part));
      }
    });
    node.parentNode.replaceChild(frag, node);
  });
  return first;
}
var searched = document.querySelector("[data-mark]");
if (searched) {
  var words = (searched.getAttribute("data-mark").match(/"[^"]+"|\S+/g) || []).map(function (w) {
    return w.replace(/^"|"$/g, "");
  }).filter(function (w) {
    return w.length > 1 && w.charAt(0) !== "-" && w.toLowerCase() !== "or";
  });
  markText(document.querySelector(".turn[data-target]") || searched, words, "search-mark");
}
document.querySelectorAll(".secret-marks").forEach(function (list) {
  var secrets = Array.prototype.map.call(list.querySelectorAll("li"), function (li) { return li.textContent; });
  markText(list.closest(".turn"), secrets, "secret");
});

// Brings what a link points at into view: the turn the server marked or
// #turn-<n> names, opened; a message (#m-<id>, or #t-<id> in the thread
// beside the conversation); the thread on a narrow screen, where it
// stands above the conversation; else the first unread message, else the
// newest one.
var narrow = window.matchMedia && window.matchMedia("(max-width: 50rem)").matches;
var target = document.querySelector("[data-target]") ||
  (/^#turn-\d+$/.test(location.hash) && document.getElementById(location.hash.slice(1)));
var message = /^#[mt]-[\w-]+$/.test(location.hash) &&
  (document.getElementById(location.hash.slice(1)) || document.getElementById("t-" + location.hash.slice(3)));
var threadHead = document.getElementById("thread-h");
if (target) {
  for (var d = target.closest("details"); d; d = d.parentElement.closest("details")) {
    d.open = true;
  }
  var details = target.querySelector("details");
  if (details) {
    details.open = true;
  }
  target.scrollIntoView();
} else if (message) {
  message.classList.add("flash");
  message.scrollIntoView({ block: "center" });
} else if (threadHead && narrow) {
  threadHead.focus({ preventScroll: true });
  threadHead.scrollIntoView();
} else if (!location.hash && document.getElementById("unread")) {
  document.getElementById("unread").scrollIntoView({ block: "start" });
} else if (!location.hash && document.querySelector(".conversation #latest")) {
  document.getElementById("latest").scrollIntoView({ block: "end" });
}

// The room list filters as one types.
var roomFilter = document.querySelector("[data-room-filter]");
if (roomFilter) {
  roomFilter.addEventListener("input", function () {
    var q = roomFilter.value.trim().toLowerCase();
    document.querySelectorAll(".room-row[data-name]").forEach(function (row) {
      row.hidden = q !== "" && row.getAttribute("data-name").toLowerCase().indexOf(q) < 0;
    });
  });
}

// An expired sign-in shows a banner before the reader types into a form
// that would fail.
function signedOut() {
  var banner = document.querySelector("[data-signin-banner]");
  if (!banner || !banner.hidden) {
    return;
  }
  var link = banner.querySelector("[data-signin-link]");
  link.href = "/auth/login?return=" + encodeURIComponent(location.pathname + location.search);
  banner.hidden = false;
}
document.addEventListener("htmx:responseError", function (event) {
  if (event.detail.xhr && event.detail.xhr.status === 401) {
    signedOut();
  }
});

// Live updates (events.go): the count of what waits in the tab's title and
// the header, new messages in the open room and its thread. Now offers to
// show new items rather than replacing what one may be typing.
var live = document.body.hasAttribute("data-live") && window.EventSource && window.fetch;
if (live) {
  var baseTitle = document.title.replace(/^\(\d+\) /, "");
  var room = document.body.getAttribute("data-live-room");
  var conversation = document.querySelector(".conversation[data-newest-seq]");
  var shownSeq = conversation ? parseInt(conversation.getAttribute("data-newest-seq"), 10) : 0;
  var shownInbox = null;
  var countEl = document.querySelector("[data-inbox-count]");
  if (countEl) {
    shownInbox = parseInt(countEl.textContent, 10);
  } else if (document.querySelector(".for-you")) {
    shownInbox = 0;
  }

  var showCount = function (n) {
    document.title = (n > 0 ? "(" + n + ") " : "") + baseTitle;
    var nav = document.querySelector("[data-nav-count]");
    if (nav) {
      nav.textContent = n > 0 ? " " + n : "";
      nav.hidden = n === 0;
      nav.setAttribute("aria-label", n + " waiting for you");
    }
    var news = document.querySelector("[data-live-news]");
    if (news && shownInbox !== null && n !== shownInbox) {
      news.hidden = false;
    }
  };
  var reload = document.querySelector("[data-live-reload]");
  if (reload) {
    reload.addEventListener("click", function () { location.reload(); });
  }

  var add = function (url, into, prefix) {
    return fetch(url, { credentials: "same-origin", headers: { "HX-Request": "true" } }).then(function (resp) {
      if (resp.status === 401) {
        signedOut();
        return null;
      }
      if (resp.headers.get("X-Barcamp-Reload")) {
        location.reload();
        return null;
      }
      return resp.ok ? resp.text() : null;
    }).then(function (html) {
      if (!html) {
        return;
      }
      var box = document.createElement("div");
      box.innerHTML = html;
      Array.prototype.forEach.call(box.querySelectorAll("article.msg"), function (el) {
        if (!document.getElementById(el.id)) {
          el.classList.add("arrived");
          into.parentNode.insertBefore(el, into);
          localTimes(el);
        }
      });
      var empty = into.parentNode.querySelector(".empty");
      if (empty) {
        empty.remove();
      }
    });
  };

  var followRoom = function (seq) {
    if (!conversation || seq <= shownSeq) {
      return;
    }
    var after = shownSeq;
    shownSeq = seq;
    var atEnd = window.innerHeight + window.scrollY >= document.body.scrollHeight - 80;
    var ret = encodeURIComponent(conversation.getAttribute("data-return") || "");
    // A hidden page does not read the room; it does once it is shown.
    var hidden = document.hidden ? "&hidden=1" : "";
    if (hidden) {
      unreadSeq = seq;
    }
    add("/rooms/" + room + "/since?after=" + after + hidden + "&return=" + ret, document.getElementById("latest"), "m-").then(function () {
      if (atEnd && !document.querySelector("#thread-h")) {
        document.getElementById("latest").scrollIntoView({ block: "end" });
      }
    });
    var thread = document.querySelector("[data-thread-root]");
    if (thread) {
      add("/rooms/" + room + "/since?after=" + after + "&thread=" + thread.getAttribute("data-thread-root") +
        "&return=" + ret, document.getElementById("thread-latest"), "t-");
    }
  };

  var unreadSeq = 0;
  document.addEventListener("visibilitychange", function () {
    if (document.hidden || !unreadSeq) {
      return;
    }
    var headers = {};
    try {
      headers = JSON.parse(document.body.getAttribute("hx-headers") || "{}");
    } catch (e) {
      headers = {};
    }
    headers["Content-Type"] = "application/x-www-form-urlencoded";
    fetch("/rooms/" + room + "/read", { method: "POST", credentials: "same-origin", headers: headers, body: "seq=" + unreadSeq });
    unreadSeq = 0;
  });

  var source = new EventSource("/events" + (room ? "?room=" + encodeURIComponent(room) : ""));
  source.addEventListener("inbox", function (event) {
    showCount(JSON.parse(event.data).count);
  });
  source.addEventListener("room", function (event) {
    followRoom(JSON.parse(event.data).seq);
  });
  source.addEventListener("signin", function () {
    source.close();
    signedOut();
  });
  source.onerror = function () {
    // The browser retries by itself; an expired sign-in would fail forever.
    fetch("/auth/state", { credentials: "same-origin" }).then(function (resp) {
      if (resp.status === 401) {
        source.close();
        signedOut();
      }
    });
  };
}
