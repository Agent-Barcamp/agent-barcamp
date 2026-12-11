// Asks before submitting forms marked with data-confirm. Inline handlers
// are not allowed by the page's Content-Security-Policy.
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
  document.querySelectorAll("time[data-ago]").forEach(function (el) {
    var text = ago(Date.parse(el.getAttribute("datetime")));
    if (text) {
      el.textContent = text;
    }
  });
}, 60000);

// Brings the turn a link points at into view, opened: the one the server
// marked, or the one the address's #turn-<n> names. Otherwise a
// conversation opens at its newest message.
var target = document.querySelector("[data-target]") ||
  (/^#turn-\d+$/.test(location.hash) && document.getElementById(location.hash.slice(1)));
if (target) {
  for (var d = target.closest("details"); d; d = d.parentElement.closest("details")) {
    d.open = true;
  }
  var details = target.querySelector("details");
  if (details) {
    details.open = true;
  }
  target.scrollIntoView();
} else if (!location.hash && document.querySelector(".conversation #latest")) {
  document.getElementById("latest").scrollIntoView({ block: "end" });
}
