// Asks before submitting forms marked with data-confirm. Inline handlers
// are not allowed by the page's Content-Security-Policy.
document.addEventListener("submit", function (event) {
  var text = event.target.getAttribute("data-confirm");
  if (text && !window.confirm(text)) {
    event.preventDefault();
  }
});

// Brings the turn a message link points at into view.
var target = document.querySelector("[data-target]");
if (target) {
  target.scrollIntoView();
}
