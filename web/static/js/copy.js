// Copy buttons: <button data-copy-target="element-id">.
(function () {
  document.querySelectorAll('button[data-copy-target]').forEach(function (btn) {
    btn.addEventListener('click', function () {
      var el = document.getElementById(btn.getAttribute('data-copy-target'));
      if (!el) return;
      var text = el.textContent;
      function done() {
        var old = btn.textContent;
        btn.textContent = 'Copied';
        setTimeout(function () { btn.textContent = old; }, 1500);
      }
      function manual() { window.prompt('Copy this:', text); }
      // The clipboard API only exists on https and localhost.
      if (navigator.clipboard) navigator.clipboard.writeText(text).then(done, manual);
      else manual();
    });
  });
})();
