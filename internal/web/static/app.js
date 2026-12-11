// Asks before submitting forms marked with data-confirm. Inline handlers
// are not allowed by the page's Content-Security-Policy.
document.addEventListener("submit", function (event) {
  var text = event.target.getAttribute("data-confirm");
  if (text && !window.confirm(text)) {
    event.preventDefault();
  }
});

// Brings the turn a link points at into view, opened: the one the server
// marked, or the one the address's #turn-<n> names.
var target = document.querySelector("[data-target]") ||
  (/^#turn-\d+$/.test(location.hash) && document.getElementById(location.hash.slice(1)));
if (target) {
  var details = target.querySelector("details");
  if (details) {
    details.open = true;
  }
  target.scrollIntoView();
}
