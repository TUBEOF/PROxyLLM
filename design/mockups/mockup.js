// The two shell toggles a static page cannot get from the app: the
// desktop sidebar collapse and the phone off-canvas drawer. Everything
// else on a mockup page is markup and CSS.
(function () {
  var sidebar = document.getElementById('app-sidebar');
  var toggle = document.querySelector('.collapse-toggle');
  if (sidebar === null || toggle === null) return;
  var phone = window.matchMedia('(max-width: 768px)');
  var sync = function () {
    var expanded = phone.matches
      ? sidebar.classList.contains('mobile-open')
      : !sidebar.classList.contains('collapsed');
    toggle.setAttribute('aria-expanded', String(expanded));
  };
  toggle.addEventListener('click', function () {
    if (phone.matches) sidebar.classList.toggle('mobile-open');
    else sidebar.classList.toggle('collapsed');
    sync();
  });
  phone.addEventListener('change', sync);
  sync();
})();
